// Package turnbudget meters one turn independently of model stopping and task
// completion. It does not estimate missing provider usage or invent prices.
// A provider that never reports usage is bounded: after
// MaxConsecutiveUnmetered non-strict attempts with a missing or malformed
// counter, the turn stops with budget_unavailable. Strict mode stops on the
// first such attempt.
package turnbudget

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"
)

// Default budget limits applied when a Policy omits the corresponding field.
// Explicit zero disables an individual cap.
const (
	DefaultMaxDuration       = time.Hour
	DefaultMaxToolCalls      = int64(1000)
	DefaultMaxConcurrentJobs = int64(8)
	DefaultMaxTokens         = int64(2_000_000)
	DefaultMaxSessionTokens  = int64(10_000_000)
	// MaxConsecutiveUnmetered is how many provider attempts in a row may
	// finish without complete usage before a non-strict turn stops. It applies
	// to missing and malformed counters alike, including when every cap is
	// disabled, so a provider that never reports usage cannot run unbound.
	// Strict mode stops on the first incomplete attempt instead.
	MaxConsecutiveUnmetered = 2
)

// Policy uses nil for defaults and explicit zero to disable an individual cap.
// MaxSessionTokens and MaxSessionCostUSD enforce cumulative limits persisted
// across turns and --resume within the same session. StrictMetering opts into
// fail-closed enforcement when historical or provider metering has gaps.
type Policy struct {
	MaxDurationSeconds *int64   `json:"maxDurationSeconds,omitempty"`
	MaxToolCalls       *int64   `json:"maxToolCalls,omitempty"`
	MaxConcurrentJobs  *int64   `json:"maxConcurrentJobs,omitempty"`
	MaxTokens          *int64   `json:"maxTokens,omitempty"`
	MaxCostUSD         *float64 `json:"maxCostUSD,omitempty"`
	MaxSessionTokens   *int64   `json:"maxSessionTokens,omitempty"`
	MaxSessionCostUSD  *float64 `json:"maxSessionCostUSD,omitempty"`
	StrictMetering     *bool    `json:"strictMetering,omitempty"`
}

type Limits struct {
	Duration       time.Duration `json:"duration_ns"`
	ToolCalls      int64         `json:"tool_calls"`
	ConcurrentJobs int64         `json:"concurrent_jobs"`
	Tokens         int64         `json:"tokens"`
	CostUSD        float64       `json:"cost_usd"`
	SessionTokens  int64         `json:"session_tokens,omitempty"`
	SessionCostUSD float64       `json:"session_cost_usd,omitempty"`
	StrictMetering bool          `json:"strict_metering,omitempty"`
}

func (p *Policy) Resolve() (Limits, error) {
	l := Limits{
		Duration:       DefaultMaxDuration,
		ToolCalls:      DefaultMaxToolCalls,
		ConcurrentJobs: DefaultMaxConcurrentJobs,
		Tokens:         DefaultMaxTokens,
		SessionTokens:  DefaultMaxSessionTokens,
	}
	if p == nil {
		return l, nil
	}
	for _, v := range []*int64{p.MaxDurationSeconds, p.MaxToolCalls, p.MaxConcurrentJobs, p.MaxTokens, p.MaxSessionTokens} {
		if v != nil && *v < 0 {
			return Limits{}, fmt.Errorf("turn budget limits cannot be negative")
		}
	}
	if p.MaxDurationSeconds != nil {
		if *p.MaxDurationSeconds > math.MaxInt64/int64(time.Second) {
			return Limits{}, fmt.Errorf("turn duration overflows time.Duration")
		}
		l.Duration = time.Duration(*p.MaxDurationSeconds) * time.Second
	}
	if p.MaxToolCalls != nil {
		l.ToolCalls = *p.MaxToolCalls
	}
	if p.MaxConcurrentJobs != nil {
		l.ConcurrentJobs = *p.MaxConcurrentJobs
	}
	if p.MaxTokens != nil {
		l.Tokens = *p.MaxTokens
	}
	if p.MaxSessionTokens != nil {
		l.SessionTokens = *p.MaxSessionTokens
	}
	if p.MaxCostUSD != nil {
		if !finiteNonnegative(*p.MaxCostUSD) {
			return Limits{}, fmt.Errorf("turn dollar limit must be finite and nonnegative")
		}
		l.CostUSD = *p.MaxCostUSD
	}
	if p.MaxSessionCostUSD != nil {
		if !finiteNonnegative(*p.MaxSessionCostUSD) {
			return Limits{}, fmt.Errorf("session dollar limit must be finite and nonnegative")
		}
		l.SessionCostUSD = *p.MaxSessionCostUSD
	}
	if p.StrictMetering != nil {
		l.StrictMetering = *p.StrictMetering
	}
	return l, nil
}

// Clone prevents a config merge or later caller edit from sharing limit pointers.
func (p *Policy) Clone() *Policy {
	if p == nil {
		return nil
	}
	q := *p
	cloneInt := func(v *int64) *int64 {
		if v == nil {
			return nil
		}
		n := *v
		return &n
	}
	cloneFloat := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		n := *v
		return &n
	}
	q.MaxDurationSeconds = cloneInt(p.MaxDurationSeconds)
	q.MaxToolCalls = cloneInt(p.MaxToolCalls)
	q.MaxConcurrentJobs = cloneInt(p.MaxConcurrentJobs)
	q.MaxTokens = cloneInt(p.MaxTokens)
	q.MaxSessionTokens = cloneInt(p.MaxSessionTokens)
	q.MaxCostUSD = cloneFloat(p.MaxCostUSD)
	q.MaxSessionCostUSD = cloneFloat(p.MaxSessionCostUSD)
	if p.StrictMetering != nil {
		b := *p.StrictMetering
		q.StrictMetering = &b
	}
	return &q
}

// Exceeded is a resource stop, never a successful completion or user abort.
// Used may exceed Limit for usage delivered after an in-flight request ends.
type Exceeded struct {
	Resource string  `json:"resource"`
	Limit    float64 `json:"limit"`
	Used     float64 `json:"used"`
}

func (e *Exceeded) Error() string {
	return fmt.Sprintf("turn %s budget exhausted: used %g, limit %g", e.Resource, e.Used, e.Limit)
}

// Unavailable means a requested meter cannot be enforced from real evidence.
// It remains sticky for the turn: a later measured request cannot fill the gap.
type Unavailable struct {
	Resource string `json:"resource"`
	Reason   string `json:"reason"`
}

func (e *Unavailable) Error() string {
	return fmt.Sprintf("turn %s budget unavailable: %s", e.Resource, e.Reason)
}

// Usage distinguishes reported token counts and cost priced from configured
// rates from absent data. Both cost fields must be nil when usage or required
// rates are unknown; a local token estimate is not reported usage.
type Usage struct {
	Tokens  *int64
	CostUSD *float64
	// ExactCostUSD accepts a decimal-priced amount without a float conversion.
	// Supply at most one cost representation. RecordUsage copies the value.
	ExactCostUSD *big.Rat
	// TokensPartial retains a reported subtotal without claiming the entire
	// attempt was measured (for example, a stream lost its output counter).
	TokensPartial bool
	// FailedAttempt marks a request that did not complete, such as a retryable
	// transport or gateway error. Those stay on the lower-bound ledger but do
	// not advance the consecutive-unmetered bound: a provider that is merely
	// down must keep the normal retry budget. A completed response with missing
	// or malformed usage does advance it.
	FailedAttempt bool
	// CostNotMetered means this call is not pricing the attempt, and a nil
	// token count is not a token report either. Neither counter becomes a gap.
	// Dollar-cap callers omit it so a missing price is still unknown, and a
	// supplied token count is still checked.
	CostNotMetered bool
}

type State struct {
	Started                time.Time `json:"started"`
	Limits                 Limits    `json:"limits"`
	ToolCalls              int64     `json:"tool_calls"`
	ReportedTokens         int64     `json:"reported_tokens"`
	TokensComplete         bool      `json:"tokens_complete"`
	RecordedCostUSD        float64   `json:"recorded_cost_usd"`
	CostComplete           bool      `json:"cost_complete"`
	SessionReportedTokens  int64     `json:"session_reported_tokens,omitempty"`
	SessionTokensComplete  bool      `json:"session_tokens_complete,omitempty"`
	SessionRecordedCostUSD float64   `json:"session_recorded_cost_usd,omitempty"`
	SessionCostComplete    bool      `json:"session_cost_complete,omitempty"`
	BaselineIncomplete     bool      `json:"baseline_incomplete,omitempty"`
	UnmeteredAttempts      int       `json:"unmetered_attempts,omitempty"`
	// ConsecutiveUnmetered counts attempts in a row whose token or cost
	// evidence was missing or malformed. A complete report resets it.
	// SeedConsecutiveUnmetered carries the count across turns; RecordUsage
	// keeps it for the rest of the turn.
	ConsecutiveUnmetered int `json:"consecutive_unmetered,omitempty"`
	// CostCap is None when no turn dollar cap is configured (omitted or
	// explicit zero: both disable the cap), Enforced when an active cap
	// has pricing evidence, and Unenforced when an active cap cannot be priced.
	CostCap CostCap `json:"cost_cap"`
	// SessionCostCap is the same label for the cumulative dollar cap.
	SessionCostCap CostCap `json:"session_cost_cap"`
	// CostCapEnforced is false when an active dollar cap cannot be priced.
	// RecordedCostUSD is then a lower bound, not evidence the cap was met.
	// It is also false when no turn dollar cap is configured; use CostCap
	// to tell "none" from "unenforced".
	CostCapEnforced bool `json:"cost_cap_enforced"`
	// SessionCostCapEnforced is the same label for the cumulative dollar cap.
	SessionCostCapEnforced bool `json:"session_cost_cap_enforced"`
	// CostCapUnenforcedReason explains why an active dollar cap is not enforced.
	// Empty when every active dollar cap has pricing evidence.
	CostCapUnenforcedReason string `json:"cost_cap_unenforced_reason,omitempty"`
	// LowerBound records that a non-strict active cap is compared against an
	// incomplete journal or missing usage. The recorded totals can be below spend.
	LowerBound bool `json:"lower_bound,omitempty"`
}

// Tracker is owned by the serial agent loop. Every provider attempt, including
// retries/compaction/grace, must report Usage once; tools are reserved per batch.
type Tracker struct {
	children      map[*ChildAllowance]bool // whether each live claim belongs to a background slot
	parentReserve capacity
	state         State
	unavailable   *Unavailable
	// Interpret each finite float's shortest round-trip decimal as its USD
	// amount. Accumulate and compare those decimals exactly, without rounding
	// each request to a fixed unit (which could erase tiny billable amounts).
	cost                   big.Rat
	costLimit              big.Rat
	sessionCost            big.Rat
	sessionCostLimit       big.Rat
	strictLowerBoundTokens bool
	strictLowerBoundCost   bool
	consecutiveUnmetered   int
}

// CostCap is the user-visible dollar-cap label.
type CostCap string

const (
	// CostCapNone means the dollar limit is disabled. An omitted policy
	// and an explicit zero both resolve to that.
	CostCapNone CostCap = "none"
	// CostCapEnforced means a positive dollar cap can be priced.
	CostCapEnforced CostCap = "enforced"
	// CostCapUnenforced means a positive dollar cap has no pricing evidence.
	CostCapUnenforced CostCap = "unenforced"
)

// CostCapState reports none for a disabled limit. A positive limit is
// enforced only when rates are available.
func CostCapState(limit float64, ratesAvailable bool) CostCap {
	if limit == 0 {
		return CostCapNone
	}
	if ratesAvailable {
		return CostCapEnforced
	}
	return CostCapUnenforced
}

// HasUnenforcedCostCap reports whether either active dollar cap lacks pricing.
func (s State) HasUnenforcedCostCap() bool {
	return s.CostCap == CostCapUnenforced || s.SessionCostCap == CostCapUnenforced
}

// Label reports the dollar-cap state for the resolved limits and the rates
// available now. Callers that have not run a turn use this instead of copying
// the enforcement fields.
func Label(limits Limits, ratesAvailable bool) State {
	turn := CostCapState(limits.CostUSD, ratesAvailable)
	session := CostCapState(limits.SessionCostUSD, ratesAvailable)
	state := State{
		Limits:                 limits,
		CostCap:                turn,
		SessionCostCap:         session,
		CostCapEnforced:        turn == CostCapEnforced,
		SessionCostCapEnforced: session == CostCapEnforced,
	}
	if turn == CostCapUnenforced || session == CostCapUnenforced {
		state.CostCapUnenforcedReason = "no configured rates; recorded cost is a lower bound"
	}
	return state
}

// WithCurrentRates keeps recorded usage and replaces only the dollar-cap
// labels. A model switch must not keep claiming the previous model's rates.
func (s State) WithCurrentRates(ratesAvailable bool) State {
	labeled := Label(s.Limits, ratesAvailable)
	s.CostCap = labeled.CostCap
	s.SessionCostCap = labeled.SessionCostCap
	s.CostCapEnforced = labeled.CostCapEnforced
	s.SessionCostCapEnforced = labeled.SessionCostCapEnforced
	s.CostCapUnenforcedReason = labeled.CostCapUnenforcedReason
	return s
}

func New(policy *Policy, started time.Time, ratesAvailable bool) (*Tracker, error) {
	limits, err := policy.Resolve()
	if err != nil {
		return nil, err
	}
	labeled := Label(limits, ratesAvailable)
	if labeled.HasUnenforcedCostCap() {
		if limits.StrictMetering {
			resource := "cost_usd"
			if limits.CostUSD == 0 {
				resource = "session_cost_usd"
			}
			return nil, &Unavailable{Resource: resource, Reason: "no configured rates"}
		}
		labeled.CostComplete = false
		labeled.BaselineIncomplete = true
		labeled.LowerBound = true
	} else {
		labeled.CostComplete = true
	}
	labeled.Started = started
	labeled.TokensComplete = true
	labeled.SessionTokensComplete = true
	labeled.SessionCostComplete = labeled.CostComplete
	b := &Tracker{state: labeled}
	b.costLimit.Set(decimal(limits.CostUSD))
	b.sessionCostLimit.Set(decimal(limits.SessionCostUSD))
	return b, nil
}

// SeedSessionUsage initializes cumulative session counters from the persisted
// usage journal so session-level caps survive across turns and --resume.
func (b *Tracker) SeedSessionUsage(tokens int64, costUSD *big.Rat, tokensComplete, costComplete bool) error {
	return b.seedSessionUsage(tokens, costUSD, tokensComplete, costComplete, false)
}

// SeedSessionLowerBound initializes cumulative session counters from an
// explicitly acknowledged lower-bound baseline, keeping LowerBound and
// BaselineIncomplete visible while allowing strict metering to enforce caps
// against the recorded subtotal and subsequent complete attempts.
func (b *Tracker) SeedSessionLowerBound(tokens int64, costUSD *big.Rat, tokensComplete, costComplete bool) error {
	return b.seedSessionUsage(tokens, costUSD, tokensComplete, costComplete, true)
}

func (b *Tracker) seedSessionUsage(tokens int64, costUSD *big.Rat, tokensComplete, costComplete, allowStrictLowerBound bool) error {
	amount, _ := costUSD.Float64()
	if tokens < 0 || costUSD.Sign() < 0 || !finiteNonnegative(amount) {
		b.state.SessionTokensComplete = false
		b.state.SessionCostComplete = false
		if b.state.Limits.SessionTokens > 0 {
			return b.unmetered("session_tokens", "invalid persisted session usage")
		}
		if b.state.Limits.SessionCostUSD > 0 {
			return b.unmetered("session_cost_usd", "invalid persisted session cost")
		}
		return nil
	}
	b.state.SessionReportedTokens = tokens
	b.state.SessionTokensComplete = tokensComplete
	b.sessionCost.Set(costUSD)
	b.state.SessionRecordedCostUSD = amount
	// Current model rates govern new attempts. Historical coverage comes
	// from the estimates saved with the attempts that made up the baseline.
	b.state.SessionCostComplete = costComplete
	if (b.state.Limits.SessionTokens > 0 && !tokensComplete) || (b.state.Limits.SessionCostUSD > 0 && !b.state.SessionCostComplete) {
		b.state.BaselineIncomplete = true
		b.state.LowerBound = true
	}
	if b.state.Limits.StrictMetering {
		if allowStrictLowerBound {
			b.strictLowerBoundTokens = !tokensComplete
			b.strictLowerBoundCost = !b.state.SessionCostComplete
			return nil
		}
		if b.state.Limits.SessionTokens > 0 && !tokensComplete {
			return b.unmetered("session_tokens", "persisted session usage is incomplete")
		}
		if b.state.Limits.SessionCostUSD > 0 && !b.state.SessionCostComplete {
			return b.unmetered("session_cost_usd", "persisted session cost is incomplete")
		}
	}
	return nil
}

// SeedConsecutiveUnmetered resumes the cross-turn count of completed attempts
// whose usage was missing or malformed. A new tracker starts at zero, so a
// session whose provider never reports usage would otherwise reset the bound
// every turn. A negative count is ignored. Anything already past the bound
// is capped at the bound, so the next gap stops the turn and a persisted
// count can never overflow the increment.
func (b *Tracker) SeedConsecutiveUnmetered(n int) {
	if n > MaxConsecutiveUnmetered {
		n = MaxConsecutiveUnmetered
	}
	if n > 0 {
		b.consecutiveUnmetered = n
		b.state.ConsecutiveUnmetered = n
	}
}

func (b *Tracker) State() State { return b.state }
func (b *Tracker) Deadline() (time.Time, bool) {
	if b.state.Limits.Duration == 0 {
		return time.Time{}, false
	}
	return b.state.Started.Add(b.state.Limits.Duration), true
}
func (b *Tracker) CheckDuration(now time.Time) error {
	if d, ok := b.Deadline(); ok && !now.Before(d) {
		return &Exceeded{Resource: "duration_seconds", Limit: b.state.Limits.Duration.Seconds(), Used: now.Sub(b.state.Started).Seconds()}
	}
	return nil
}

// CheckRequest permits the final response to use exactly the token/dollar cap,
// but never starts another provider attempt once that cap has been spent.
func (b *Tracker) CheckRequest(now time.Time) error {
	if err := b.CheckDuration(now); err != nil {
		return err
	}
	if b.unavailable != nil {
		return b.unavailable
	}
	l, s := b.state.Limits, b.state
	if l.Tokens > 0 && s.ReportedTokens >= l.Tokens {
		return &Exceeded{Resource: "tokens", Limit: float64(l.Tokens), Used: float64(s.ReportedTokens)}
	}
	if l.SessionTokens > 0 && s.SessionReportedTokens >= l.SessionTokens {
		return &Exceeded{Resource: "session_tokens", Limit: float64(l.SessionTokens), Used: float64(s.SessionReportedTokens)}
	}
	if l.CostUSD > 0 && s.CostCapEnforced && b.cost.Cmp(&b.costLimit) >= 0 {
		return &Exceeded{Resource: "cost_usd", Limit: l.CostUSD, Used: s.RecordedCostUSD}
	}
	if l.SessionCostUSD > 0 && s.SessionCostCapEnforced && b.sessionCost.Cmp(&b.sessionCostLimit) >= 0 {
		return &Exceeded{Resource: "session_cost_usd", Limit: l.SessionCostUSD, Used: s.SessionRecordedCostUSD}
	}
	return nil
}

// ReserveTools is atomic for a provider batch. A rejected batch does not consume
// slots and must not execute a prefix. Counts include refused/invalid requests.
func (b *Tracker) ReserveTools(n int64) error {
	if n < 0 || n > math.MaxInt64-b.state.ToolCalls {
		return fmt.Errorf("invalid tool reservation")
	}
	next := b.state.ToolCalls + n
	if limit := b.state.Limits.ToolCalls; limit > 0 && next > limit {
		return &Exceeded{Resource: "tool_calls", Limit: float64(limit), Used: float64(next)}
	}
	b.state.ToolCalls = next
	return nil
}

// CheckJobLaunch uses an Executor-wide count, including retained sessions. It
// does not reserve IDs or expose another session's output. The loop serializes
// launches and obtains a fresh count before every potentially backgrounded call.
func (b *Tracker) CheckJobLaunch(running int64) error {
	if running < 0 || running == math.MaxInt64 {
		return fmt.Errorf("invalid running job count")
	}
	if limit := b.state.Limits.ConcurrentJobs; limit > 0 && running >= limit {
		return &Exceeded{Resource: "concurrent_jobs", Limit: float64(limit), Used: float64(running) + 1}
	}
	return nil
}

// RecordUsage retains real consumption even if it exceeds the cap. Missing
// counters remain unknown, not zero. A non-strict turn may absorb
// MaxConsecutiveUnmetered attempts in a row whose usage is missing or
// malformed; the next one stops with budget_unavailable. A later complete
// report resets that run. Limits stop future requests; one already running
// request can exceed them before the provider reports its final usage.
func (b *Tracker) RecordUsage(u Usage) error {
	missingTokens := false
	missingCost := false
	malformed := false
	if u.Tokens == nil {
		if !u.CostNotMetered {
			b.state.TokensComplete = false
			b.state.SessionTokensComplete = false
			missingTokens = true
		}
	} else if *u.Tokens < 0 || *u.Tokens > math.MaxInt64-b.state.ReportedTokens || *u.Tokens > math.MaxInt64-b.state.SessionReportedTokens {
		b.state.TokensComplete = false
		b.state.SessionTokensComplete = false
		malformed = true
		b.noteMeteringGap(true, false)
		if *u.Tokens >= 0 && *u.Tokens <= math.MaxInt64-b.state.ReportedTokens {
			b.state.ReportedTokens += *u.Tokens
		}
	} else {
		b.state.ReportedTokens += *u.Tokens
		b.state.SessionReportedTokens += *u.Tokens
	}
	if u.TokensPartial && !malformed {
		b.state.TokensComplete = false
		b.state.SessionTokensComplete = false
		missingTokens = true
	}
	var cost *big.Rat
	invalidCost := false
	if u.ExactCostUSD != nil {
		invalidCost = u.CostUSD != nil || u.ExactCostUSD.Sign() < 0
		if !invalidCost {
			cost = u.ExactCostUSD
		}
	} else if u.CostUSD != nil {
		invalidCost = !finiteNonnegative(*u.CostUSD)
		if !invalidCost {
			cost = decimal(*u.CostUSD)
		}
	}
	if invalidCost {
		if u.CostNotMetered {
			invalidCost = false
		} else {
			b.state.CostComplete = false
			b.state.SessionCostComplete = false
			malformed = true
			b.noteMeteringGap(false, true)
		}
	} else if cost == nil {
		// Coverage includes every attempt, even when only tokens gate admission.
		b.state.CostComplete = false
		b.state.SessionCostComplete = false
		missingCost = !u.CostNotMetered && (b.state.Limits.CostUSD > 0 || b.state.Limits.SessionCostUSD > 0)
	} else {
		next := new(big.Rat).Add(&b.cost, cost)
		nextSession := new(big.Rat).Add(&b.sessionCost, cost)
		amount, _ := next.Float64()
		sessionAmount, _ := nextSession.Float64()
		if !finiteNonnegative(amount) || !finiteNonnegative(sessionAmount) {
			if u.CostNotMetered {
				// The caller is not pricing this attempt. An unusable amount
				// is ignored rather than opening a cost gap.
			} else {
				if !finiteNonnegative(amount) {
					b.state.CostComplete = false
				}
				if !finiteNonnegative(sessionAmount) {
					b.state.SessionCostComplete = false
				}
				malformed = true
				b.noteMeteringGap(false, true)
			}
		} else {
			b.cost.Set(next)
			// State is a float for reporting; only the exact decimal sum
			// above is used for enforcement, even below float resolution.
			b.state.RecordedCostUSD = amount
			b.sessionCost.Set(nextSession)
			b.state.SessionRecordedCostUSD = sessionAmount
		}
	}
	if missingTokens || missingCost || malformed {
		b.state.UnmeteredAttempts++
		if !u.FailedAttempt {
			b.consecutiveUnmetered++
		}
		b.state.ConsecutiveUnmetered = b.consecutiveUnmetered
		b.noteMeteringGap(missingTokens || (malformed && (u.Tokens == nil || *u.Tokens < 0)), missingCost || (malformed && u.Tokens != nil && *u.Tokens >= 0))
	} else if !u.FailedAttempt && (!u.CostNotMetered || !missingTokens && !malformed) {
		// A failed or rejected attempt is not a complete report, so it must
		// not wipe the run of missing usage that came before it. A report the
		// caller declined to price ends the run only when its tokens were
		// actually complete: with no dollar cap, token evidence is all there is.
		b.consecutiveUnmetered = 0
		b.state.ConsecutiveUnmetered = 0
	}
	l, s := b.state.Limits, b.state
	if l.StrictMetering {
		if malformed || missingTokens || missingCost {
			resource := "tokens"
			reason := "provider usage is incomplete"
			if malformed {
				resource = malformedResource(u, missingCost, invalidCost, cost, s)
				reason = "provider usage is malformed"
			} else if missingTokens && u.Tokens == nil && !u.TokensPartial && l.Tokens == 0 && l.SessionTokens > 0 {
				resource = "session_tokens"
			} else if !missingTokens {
				resource = "cost_usd"
				if l.CostUSD == 0 {
					resource = "session_cost_usd"
				}
			}
			return b.unmetered(resource, reason)
		}
		if l.Tokens > 0 && !s.TokensComplete {
			return b.unmetered("tokens", "provider usage is incomplete")
		}
		if l.SessionTokens > 0 && !s.SessionTokensComplete && (!b.strictLowerBoundTokens || !s.TokensComplete) {
			return b.unmetered("session_tokens", "provider usage is incomplete")
		}
		if l.CostUSD > 0 && !s.CostComplete {
			return b.unmetered("cost_usd", "usage or pricing evidence is incomplete")
		}
		if l.SessionCostUSD > 0 && !s.SessionCostComplete && (!b.strictLowerBoundCost || !s.CostComplete) {
			return b.unmetered("session_cost_usd", "usage or pricing evidence is incomplete")
		}
	} else if b.consecutiveUnmetered > MaxConsecutiveUnmetered {
		resource := "tokens"
		if malformed {
			resource = malformedResource(u, missingCost, invalidCost, cost, b.state)
		} else if !missingTokens {
			resource = "cost_usd"
		}
		reason := "provider usage was not reported"
		if malformed {
			reason = "provider usage is malformed"
		}
		return b.unmetered(resource, fmt.Sprintf("%s for %d consecutive attempts (limit %d)", reason, b.consecutiveUnmetered, MaxConsecutiveUnmetered))
	}
	if b.unavailable != nil {
		return b.unavailable
	}
	if l.Tokens > 0 && s.ReportedTokens > l.Tokens {
		return &Exceeded{Resource: "tokens", Limit: float64(l.Tokens), Used: float64(s.ReportedTokens)}
	}
	if l.SessionTokens > 0 && s.SessionReportedTokens > l.SessionTokens {
		return &Exceeded{Resource: "session_tokens", Limit: float64(l.SessionTokens), Used: float64(s.SessionReportedTokens)}
	}
	if l.CostUSD > 0 && s.CostCapEnforced && b.cost.Cmp(&b.costLimit) > 0 {
		return &Exceeded{Resource: "cost_usd", Limit: l.CostUSD, Used: s.RecordedCostUSD}
	}
	if l.SessionCostUSD > 0 && s.SessionCostCapEnforced && b.sessionCost.Cmp(&b.sessionCostLimit) > 0 {
		return &Exceeded{Resource: "session_cost_usd", Limit: l.SessionCostUSD, Used: s.SessionRecordedCostUSD}
	}
	return nil
}

// malformedResource names the counter a bad report broke. Cost wins when
// the token count itself was usable and only the price was not.
func malformedResource(u Usage, missingCost, invalidCost bool, cost *big.Rat, s State) string {
	if u.Tokens != nil && *u.Tokens >= 0 && (missingCost || invalidCost || (cost != nil && (!s.CostComplete || !s.SessionCostComplete))) {
		return "cost_usd"
	}
	if u.Tokens == nil && (invalidCost || missingCost) {
		return "cost_usd"
	}
	return "tokens"
}

// noteMeteringGap labels an incomplete non-strict meter as a lower bound.
// Recorded totals still stop the turn. Only a cap with no price schedule is
// unenforced, because that subtotal cannot grow.
func (b *Tracker) noteMeteringGap(tokens, cost bool) {
	l := b.state.Limits
	if l.StrictMetering {
		return
	}
	if tokens && (l.Tokens > 0 || l.SessionTokens > 0) {
		b.state.LowerBound = true
	}
	if cost && (l.CostUSD > 0 || l.SessionCostUSD > 0) {
		b.state.LowerBound = true
	}
}

func (b *Tracker) unmetered(resource, reason string) error {
	if b.unavailable == nil {
		b.unavailable = &Unavailable{Resource: resource, Reason: reason}
	}
	return b.unavailable
}
func finiteNonnegative(n float64) bool { return n >= 0 && !math.IsNaN(n) && !math.IsInf(n, 0) }

// decimal accepts only validated finite floats; FormatFloat always produces a
// decimal that Rat.SetString can parse, including scientific notation.
func decimal(n float64) *big.Rat {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(n, 'g', -1, 64))
	return r
}
