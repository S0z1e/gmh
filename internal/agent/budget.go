package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/turnbudget"
)

// A foreground child uses the same meter, including its first refusal and
// cumulative session baseline. Each loop settles its own terminal outcome.
type turnMeter struct {
	attempts       int64
	api            string
	rates          llm.Rates
	tracker        *turnbudget.Tracker
	parent         context.Context
	failure        error
	countPriceGaps bool
}

type turnResources struct {
	*turnMeter
	child        *turnbudget.ChildAllowance
	childCtx     context.Context // the active foreground child's cancellation and deadline
	childFailure error
	emittedErr   error
	recorded     bool
	warned       bool
	settled      bool
	text         string
}

func (c *Config) startBudget(parent context.Context) (context.Context, context.CancelFunc, error) {
	if c.parent != nil {
		return parent, func() {}, c.budgetRequest()
	}
	return c.startRequestBudget(parent, false)
}

func (c *Config) startRequestBudget(parent context.Context, manualCompaction bool) (context.Context, context.CancelFunc, error) {
	c.LastTurnBudget = nil
	api := ""
	if c.Client != nil {
		api = c.Client.Mode()
	}
	c.resources = &turnResources{turnMeter: &turnMeter{parent: parent, rates: c.UsageRates, api: api}}
	ratesReady := c.UsageRates.BudgetReady() && (api != "anthropic" || c.UsageRates.CacheWriteConfigured)
	policy := c.TurnBudget
	if manualCompaction {
		policy = manualCompactionPolicy(policy, ratesReady)
	}
	b, err := turnbudget.New(policy, time.Now(), ratesReady)
	if err != nil {
		c.resources.failure = err
		if manualCompaction {
			if limits, resolveErr := policy.Resolve(); resolveErr == nil {
				state := turnbudget.Label(limits, ratesReady)
				c.LastTurnBudget = &state
			}
		}
		return parent, func() {}, err
	}
	state := b.State()
	if manualCompaction {
		c.LastTurnBudget = &state
	}
	limits := state.Limits
	// An unpriced manual compaction relies on tokens alone. Keep recording
	// pricing coverage while requiring only token evidence for its gap bound.
	c.resources.countPriceGaps = (limits.CostUSD > 0 || limits.SessionCostUSD > 0) && (!manualCompaction || ratesReady)
	if c.Session != nil {
		totals, err := c.Session.UsageTotals()
		if err == nil && !limits.StrictMetering {
			b.SeedConsecutiveUnmetered(totals.TrailingUnmeteredAttempts(c.resources.countPriceGaps))
		}
		if err != nil && (limits.SessionTokens > 0 || limits.SessionCostUSD > 0) {
			unavail := &turnbudget.Unavailable{Resource: "session_tokens", Reason: err.Error()}
			if limits.SessionTokens == 0 {
				unavail.Resource = "session_cost_usd"
			}
			c.resources.failure = unavail
			return parent, func() {}, unavail
		}
		if err == nil && (limits.SessionTokens > 0 || limits.SessionCostUSD > 0) {
			costComplete := totals.CostComplete()
			if totals.RecoveryGap {
				recovery, recErr := c.Session.UsageRecovery()
				if recErr != nil {
					unavail := &turnbudget.Unavailable{Resource: "session_tokens", Reason: recErr.Error()}
					c.resources.failure = unavail
					return parent, func() {}, unavail
				}
				if limits.StrictMetering && (limits.SessionTokens > 0 || limits.SessionCostUSD > 0) {
					blocked := session.BlockingUsageError(recovery.Artifacts)
					resource := "session_tokens"
					if limits.SessionTokens == 0 {
						resource = "session_cost_usd"
					}
					unavail := &turnbudget.Unavailable{Resource: resource, Reason: blocked.Error()}
					c.resources.failure = unavail
					return parent, func() {}, unavail
				}
			}
			tokensComplete := totals.TokenCountsComplete()
			seed := b.SeedSessionUsage
			if limits.StrictMetering {
				needTokensBlock := limits.SessionTokens > 0 && !tokensComplete && !totals.LowerBoundTokensAccepted()
				needCostBlock := limits.SessionCostUSD > 0 && !costComplete && !totals.LowerBoundCostAccepted()
				if needTokensBlock || needCostBlock {
					resource := "session_tokens"
					if !needTokensBlock {
						resource = "session_cost_usd"
					}
					rootHint := "<project>"
					if c.Exec != nil && c.Exec.Root != "" {
						rootHint = c.Exec.Root
					}
					unavail := &turnbudget.Unavailable{
						Resource: resource,
						Reason:   session.IncompleteUsageError(c.Session.ID, rootHint, totals),
					}
					c.resources.failure = unavail
					return parent, func() {}, unavail
				}
				if (limits.SessionTokens > 0 && !tokensComplete) || (limits.SessionCostUSD > 0 && !costComplete) {
					seed = b.SeedSessionLowerBound
				}
			}
			if err := seed(int64(totals.Usage.TotalTokens), totals.ExactCost(), tokensComplete, costComplete); err != nil {
				c.resources.failure = err
				return parent, func() {}, err
			}
			if b.State().BaselineIncomplete {
				c.emit(Event{Kind: EventNotice, SessionID: c.Session.ID, Text: fmt.Sprintf("session %s metering baseline is incomplete; enforcing budgets against recorded lower-bound usage", c.Session.ID)})
			}
		}
	}
	c.warnUnenforcedCostCap(b.State())
	c.resources.tracker = b
	if deadline, ok := b.Deadline(); ok {
		ctx, cancel := context.WithDeadline(parent, deadline)
		return ctx, cancel, nil
	}
	return parent, func() {}, nil
}

func (c *Config) warnUnenforcedCostCap(state turnbudget.State) {
	if c.resources != nil && c.resources.warned {
		return
	}
	if !state.HasUnenforcedCostCap() {
		return
	}
	if c.resources != nil {
		c.resources.warned = true
	}
	reason := state.CostCapUnenforcedReason
	sessionID := ""
	if c.Session != nil {
		sessionID = c.Session.ID
	}
	text := "cost cap is not enforced: " + reason
	if sessionID != "" {
		text = "cost cap is not enforced for session " + sessionID + ": " + reason
	}
	c.emit(Event{Kind: EventNotice, SessionID: sessionID, Text: text})
}

// budgetError checks exhaustion, not equality: an exact-cap final response is
// allowed. CheckRequest separately forbids another attempt at equality.
func (c *Config) budgetError() error {
	r := c.resources
	if r == nil || r.parent.Err() != nil {
		return nil
	}
	now := time.Now()
	if r.tracker != nil {
		if err := r.tracker.CheckDuration(now); err != nil {
			r.failure = err
		}
	}
	if r.failure != nil || r.child == nil || r.childCtx.Err() == context.Canceled {
		return r.failure
	}
	if r.childFailure == nil {
		r.childFailure = r.child.CheckUsage(now)
	}
	return r.childFailure
}

func (r *turnResources) checkChildDispatch(requiredSlots int64) error {
	if r.child == nil {
		return nil
	}
	if err := r.childCtx.Err(); err != nil {
		return err
	}
	if r.childFailure == nil {
		r.childFailure = r.child.CheckDispatch(time.Now(), requiredSlots)
	}
	return r.childFailure
}

func (c *Config) budgetRequest() error {
	// Admission and each new investigation step require a free child slot.
	return c.budgetRequestWithChildSlots(1)
}

func (c *Config) budgetRequestWithChildSlots(requiredSlots int64) error {
	if err := c.budgetError(); err != nil {
		return err
	}
	if r := c.resources; r != nil && r.tracker != nil {
		if err := r.tracker.CheckRequest(time.Now()); err != nil {
			r.failure = err
			return err
		}
		return r.checkChildDispatch(requiredSlots)
	}
	return nil
}

// canRequestForSteering checks whether a follow-up can reach the model. A
// failed check leaves the queued prompt and the original turn outcome intact.
func (c *Config) canRequestForSteering() bool {
	r := c.resources
	if r == nil {
		return true
	}
	return r.failure == nil && (r.tracker == nil || r.tracker.CheckRequest(time.Now()) == nil)
}

func (c *Config) recordBudgetUsage(usage *llm.Usage, started time.Time, tokensComplete, priceCountsComplete, failed bool) {
	r := c.resources
	if r == nil || r.tracker == nil {
		return
	}
	r.attempts++
	var measured turnbudget.Usage
	measured.FailedAttempt = failed
	if usage != nil {
		u := *usage
		tokens := int64(u.TotalTokens)
		if u.PromptTokens < 0 || u.CompletionTokens < 0 || tokens < 0 || int64(u.CompletionTokens) > math.MaxInt64-int64(u.PromptTokens) {
			tokens = -1
		} else if sum := int64(u.PromptTokens) + int64(u.CompletionTokens); tokens < sum {
			tokens = sum
		}
		measured.Tokens = &tokens
		measured.TokensPartial = !tokensComplete
		if !u.Valid() {
			bad := int64(-1)
			measured.Tokens = &bad
			measured.TokensPartial = false
		}
		if priceCountsComplete && (r.api != "anthropic" || r.rates.CacheWriteConfigured) && tokens >= 0 && tokens == int64(u.PromptTokens)+int64(u.CompletionTokens) {
			if cost, known := r.rates.BudgetCost(u, started); known {
				measured.ExactCostUSD = cost
			}
		}
	} else if !tokensComplete {
		measured.TokensPartial = true
	}
	// Skipping a missing price still lets the tracker count token gaps.
	if !r.countPriceGaps && measured.ExactCostUSD == nil && measured.CostUSD == nil && (measured.Tokens == nil || *measured.Tokens >= 0) {
		measured.CostNotMetered = true
	}
	if err := r.tracker.RecordUsage(measured); err != nil && r.failure == nil {
		r.failure = err
	}
}

// lockTerminalOutcome freezes the budget settlement gate before cleanup waits
// (such as draining background jobs) when no budget failure has occurred yet,
// so a turn deadline expiring during cleanup cannot overwrite an already
// chosen terminal outcome like a dialog timeout.
func (c *Config) lockTerminalOutcome() {
	r := c.resources
	if r == nil || r.settled {
		return
	}
	if r.child != nil {
		c.parent.activeSubtask.finish()
		if r.childCtx.Err() != nil {
			return
		}
	}
	r.settled = c.budgetError() == nil
}

func (c *Config) budgetTerminal(e Event) Event {
	r := c.resources
	if r == nil || r.settled {
		return e
	}
	// Freeze cancellation and select the outcome before persistence and the
	// synchronous event callback. A metered deadline or charge can still
	// explain why the child's context stopped.
	if r.child != nil {
		c.parent.activeSubtask.finish()
		if err := r.childCtx.Err(); err != nil && e.TerminalReason != TerminalAbort {
			r.emittedErr, r.text = err, e.Text
			c.LastTerminalReason = TerminalAbort
			e.Kind, e.Err, e.TerminalReason, e.TaskOutcome = EventError, err, TerminalAbort, OutcomeAborted
		}
	}
	err := c.budgetError()
	r.settled = true
	if err == nil {
		return e
	}
	if c.persistErr != nil && !persistErrIsQuarantine(c.persistErr) {
		return e
	}
	reason := TerminalError
	var exceeded *turnbudget.Exceeded
	var unavailable *turnbudget.Unavailable
	var childStop *turnbudget.ChildStop
	if errors.As(err, &exceeded) {
		reason = TerminalBudgetExceeded
	}
	if errors.As(err, &unavailable) {
		reason = TerminalBudgetUnavailable
	}
	if errors.As(err, &childStop) {
		reason = TerminalReason(childStop.Reason)
	}
	if !r.recorded {
		r.recorded = true
		var state *turnbudget.State
		if r.tracker != nil {
			s := r.tracker.State()
			state = &s
		}
		data, marshalErr := json.Marshal(struct {
			Outcome TaskOutcome       `json:"outcome"`
			Reason  TerminalReason    `json:"reason"`
			Error   string            `json:"error"`
			Budget  *turnbudget.State `json:"budget,omitempty"`
		}{OutcomeIncomplete, reason, err.Error(), state})
		if marshalErr != nil {
			c.noteStorageErr(fmt.Errorf("encode budget outcome: %w", marshalErr))
		} else {
			c.persist(llm.Message{Role: "user", Kind: "task_outcome", Content: "[harness task outcome]\n" + string(data)})
		}
	}
	if c.persistErr != nil && !persistErrIsQuarantine(c.persistErr) {
		err, reason = c.persistErr, TerminalError
	}
	text := fmt.Sprintf("Task incomplete: %v. Completed actions have not been rolled back; check the current state before resuming.", err)
	if strings.TrimSpace(e.Text) != "" {
		text += "\n\nLast response:\n" + e.Text
	}
	r.emittedErr, r.text = err, text
	c.LastTerminalReason = reason
	e.Kind, e.Err, e.Text, e.TerminalReason, e.TaskOutcome = EventError, err, text, reason, OutcomeIncomplete
	return e
}

func (c *Config) finishBudget(text *string, runErr *error) {
	r := c.resources
	if r == nil {
		return
	}
	defer func() { c.resources = nil }()
	if !r.settled {
		err := c.budgetError()
		if err == nil && r.child != nil {
			// Cancellation can race a pre-dispatch refusal on a return path
			// that has yet to publish a terminal event.
			err = *runErr
		}
		if err != nil {
			c.emit(Event{Kind: EventError, Err: err, Text: *text, TerminalReason: TerminalError})
		}
	}
	if r.emittedErr != nil {
		*text, *runErr = r.text, r.emittedErr
	}
	if r.tracker != nil {
		s := r.tracker.State()
		c.LastTurnBudget = &s
	}
}

func (c *Config) reserveBudgetTools(calls []llm.ToolCall) error {
	if r := c.resources; r != nil && r.tracker != nil {
		n := int64(len(calls))
		if err := r.checkChildDispatch(n); err != nil {
			return err
		}
		if err := r.tracker.ReserveTools(n); err != nil {
			r.failure = err
			return err
		}
	}
	return c.budgetError()
}

const notExecutedKind = "not_executed"

// Calls rejected before dispatch have no committed invocation ID. Store a real
// tool result for each so resume never treats them as interrupted side effects.
func (c *Config) rejectBudgetTools(calls []llm.ToolCall, err error, startedInvocation ...string) []llm.Message {
	var results []llm.Message
	for i, tc := range calls {
		obs := fmt.Sprintf("Not executed: %v", err)
		invocation := ""
		if i == 0 && len(startedInvocation) > 0 {
			invocation = startedInvocation[0]
		} else {
			c.emit(Event{Kind: EventToolStart, ToolName: tc.Function.Name, ToolArgs: tc.Function.Arguments, ToolCallID: tc.ID})
		}
		c.emit(Event{Kind: EventToolEnd, ToolName: tc.Function.Name, ToolCallID: tc.ID, InvocationID: invocation, ToolOutput: obs, ToolErr: err})
		result := llm.Message{Role: "tool", Kind: notExecutedKind, ToolCallID: tc.ID, InvocationID: invocation, ToolError: true, Content: obs}
		results = append(results, result)
		c.persist(result)
	}
	return results
}
