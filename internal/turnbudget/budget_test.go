package turnbudget

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"
)

func number(n int64) *int64      { return &n }
func dollars(n float64) *float64 { return &n }
func boolPtr(b bool) *bool       { return &b }
func tracker(t *testing.T, p *Policy) *Tracker {
	t.Helper()
	b, err := New(p, time.Unix(1000, 0), true)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func exhausted(t *testing.T, err error, resource string) {
	t.Helper()
	var e *Exceeded
	if !errors.As(err, &e) || e.Resource != resource {
		t.Fatalf("error=%v want %s exhaustion", err, resource)
	}
	if _, err := json.Marshal(e); err != nil {
		t.Fatal(err)
	}
}
func unavailable(t *testing.T, err error, resource string) {
	t.Helper()
	var e *Unavailable
	if !errors.As(err, &e) || e.Resource != resource {
		t.Fatalf("error=%v want unavailable %s", err, resource)
	}
}
func TestDefaultsExplicitZeroAndFrozenPolicy(t *testing.T) {
	defaults := tracker(t, nil).State().Limits
	if defaults.Duration != DefaultMaxDuration || defaults.ToolCalls != DefaultMaxToolCalls || defaults.ConcurrentJobs != DefaultMaxConcurrentJobs || defaults.Tokens != DefaultMaxTokens || defaults.SessionTokens != DefaultMaxSessionTokens || defaults.CostUSD != 0 || defaults.StrictMetering {
		t.Fatalf("defaults=%+v", defaults)
	}
	p := &Policy{MaxDurationSeconds: number(0), MaxToolCalls: number(0), MaxConcurrentJobs: number(0), MaxTokens: number(0), MaxSessionTokens: number(0), MaxCostUSD: dollars(0)}
	copy := p.Clone()
	*p.MaxToolCalls = 1
	*p.MaxCostUSD = 99
	b := tracker(t, copy)
	if b.State().Limits != (Limits{}) {
		t.Fatal("explicit zero did not disable caps or clone shared pointers")
	}
	if _, ok := b.Deadline(); ok {
		t.Fatal("disabled duration has deadline")
	}
	*copy.MaxToolCalls = 1
	if err := b.ReserveTools(10000); err != nil {
		t.Fatal("tracker retained mutable config:", err)
	}
	var absent *Policy
	if absent.Clone() != nil {
		t.Fatal("nil clone lost omission")
	}
}
func TestInvalidLimitsAndMissingRates(t *testing.T) {
	for _, p := range []*Policy{
		{MaxDurationSeconds: number(-1)}, {MaxToolCalls: number(-1)}, {MaxConcurrentJobs: number(-1)}, {MaxTokens: number(-1)},
		{MaxDurationSeconds: number(math.MaxInt64)}, {MaxCostUSD: dollars(-1)}, {MaxCostUSD: dollars(math.Inf(1))}, {MaxCostUSD: dollars(math.NaN())},
	} {
		if _, err := New(p, time.Now(), true); err == nil {
			t.Fatalf("accepted %+v", p)
		}
	}
	b, err := New(&Policy{MaxCostUSD: dollars(1)}, time.Now(), false)
	if err != nil || !b.State().BaselineIncomplete || b.State().CostComplete || b.State().CostCapEnforced || b.State().CostCapUnenforcedReason == "" {
		t.Fatalf("best-effort missing rates failed: state=%+v err=%v", b.State(), err)
	}
	if err := b.RecordUsage(Usage{Tokens: number(1)}); err != nil {
		t.Fatal("unenforced cap stopped a request:", err)
	}
	if err := b.CheckRequest(b.State().Started); err != nil || b.State().CostCapEnforced {
		t.Fatal("recorded zero looked like an enforced cap:", err, b.State().CostCapEnforced)
	}
	sessionOnly, err := New(&Policy{MaxSessionCostUSD: dollars(1)}, time.Now(), false)
	if err != nil || sessionOnly.State().SessionCostCapEnforced || sessionOnly.State().CostCapEnforced == false && sessionOnly.State().Limits.CostUSD != 0 {
		t.Fatalf("session cap enforcement=%+v err=%v", sessionOnly.State(), err)
	}
	if sessionOnly.State().CostCap != CostCapNone || sessionOnly.State().CostCapEnforced || sessionOnly.State().SessionCostCap != CostCapUnenforced || sessionOnly.State().SessionCostCapEnforced || !sessionOnly.State().HasUnenforcedCostCap() {
		t.Fatalf("session-only gap marked the turn cap: %+v", sessionOnly.State())
	}
	none, err := New(nil, time.Now(), true)
	if err != nil || none.State().CostCap != CostCapNone || none.State().SessionCostCap != CostCapNone || none.State().CostCapEnforced || none.State().SessionCostCapEnforced || none.State().HasUnenforcedCostCap() {
		t.Fatalf("unset dollar cap looked enforced: %+v err=%v", none.State(), err)
	}
	zero := 0.0
	explicit, err := New(&Policy{MaxCostUSD: &zero, MaxSessionCostUSD: &zero}, time.Now(), true)
	if err != nil || explicit.State().CostCap != CostCapNone || explicit.State().SessionCostCap != CostCapNone {
		t.Fatalf("explicit zero was not a disabled cap: %+v err=%v", explicit.State(), err)
	}
	_, err = New(&Policy{MaxCostUSD: dollars(1), StrictMetering: boolPtr(true)}, time.Now(), false)
	unavailable(t, err, "cost_usd")
	_, err = New(&Policy{MaxSessionCostUSD: dollars(1), StrictMetering: boolPtr(true)}, time.Now(), false)
	unavailable(t, err, "session_cost_usd")
	if _, err := New(nil, time.Now(), false); err != nil {
		t.Fatal("disabled dollar cap required rates")
	}
}
func TestDeadlineBoundaryAndToolBatchReservation(t *testing.T) {
	b := tracker(t, &Policy{MaxDurationSeconds: number(2), MaxToolCalls: number(3)})
	deadline, ok := b.Deadline()
	if !ok {
		t.Fatal("no deadline")
	}
	if err := b.CheckDuration(deadline.Add(-time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	exhausted(t, b.CheckDuration(deadline), "duration_seconds")
	if err := b.ReserveTools(2); err != nil {
		t.Fatal(err)
	}
	exhausted(t, b.ReserveTools(2), "tool_calls")
	if b.State().ToolCalls != 2 {
		t.Fatal("rejected batch consumed slots")
	}
	if err := b.ReserveTools(1); err != nil {
		t.Fatal(err)
	}
	if err := b.CheckRequest(b.State().Started); err != nil {
		t.Fatal("tool cap blocked a tool-free final answer")
	}
	exhausted(t, b.ReserveTools(1), "tool_calls")
	if err := b.ReserveTools(-1); err == nil || b.State().ToolCalls != 3 {
		t.Fatal("negative reservation refunded tools")
	}
}
func TestJobLimitUsesLiveCountRatherThanLifetimeStarts(t *testing.T) {
	b := tracker(t, &Policy{MaxConcurrentJobs: number(2)})
	if err := b.CheckJobLaunch(1); err != nil {
		t.Fatal(err)
	}
	exhausted(t, b.CheckJobLaunch(2), "concurrent_jobs")
	if err := b.CheckJobLaunch(0); err != nil {
		t.Fatal("finished jobs never freed quota")
	}
	if err := b.CheckJobLaunch(-1); err == nil {
		t.Fatal("negative running count accepted")
	}
}
func TestUsageCountsAttemptsAndStopsFutureRequestsAtExactCap(t *testing.T) {
	b := tracker(t, &Policy{MaxTokens: number(100), MaxCostUSD: dollars(1)})
	for _, u := range []Usage{{Tokens: number(30), CostUSD: dollars(.25)}, {Tokens: number(70), CostUSD: dollars(.75)}} {
		if err := b.RecordUsage(u); err != nil {
			t.Fatal(err)
		}
	}
	s := b.State()
	if s.ReportedTokens != 100 || s.RecordedCostUSD != 1 || !s.TokensComplete || !s.CostComplete {
		t.Fatalf("state=%+v", s)
	}
	exhausted(t, b.CheckRequest(s.Started), "tokens")
	exhausted(t, b.RecordUsage(Usage{Tokens: number(1), CostUSD: dollars(.25)}), "tokens")
	if b.State().ReportedTokens != 101 || b.State().RecordedCostUSD != 1.25 {
		t.Fatal("over-budget request was refunded")
	}
	costOnly := tracker(t, &Policy{MaxCostUSD: dollars(1)})
	if err := costOnly.RecordUsage(Usage{CostUSD: dollars(1)}); err != nil {
		t.Fatal(err)
	}
	exhausted(t, costOnly.CheckRequest(costOnly.State().Started), "cost_usd")
	exhausted(t, costOnly.RecordUsage(Usage{CostUSD: dollars(.1)}), "cost_usd")
}
func TestUnknownCountersStayUnknownAndCannotBeRepairedByLaterUsage(t *testing.T) {
	for _, tc := range []struct {
		resource string
		policy   *Policy
		missing  Usage
	}{
		{"tokens", &Policy{MaxTokens: number(100), StrictMetering: boolPtr(true)}, Usage{CostUSD: dollars(.2)}},
		{"cost_usd", &Policy{MaxCostUSD: dollars(1), StrictMetering: boolPtr(true)}, Usage{Tokens: number(10)}},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			b := tracker(t, tc.policy)
			unavailable(t, b.RecordUsage(tc.missing), tc.resource)
			unavailable(t, b.RecordUsage(Usage{Tokens: number(1), CostUSD: dollars(.1)}), tc.resource)
			unavailable(t, b.CheckRequest(b.State().Started), tc.resource)
			s := b.State()
			if tc.resource == "tokens" && s.TokensComplete {
				t.Fatal("unknown tokens became complete")
			}
			if tc.resource == "cost_usd" && s.CostComplete {
				t.Fatal("unknown price became complete")
			}
		})
	}
	b := tracker(t, nil)
	if err := b.RecordUsage(Usage{}); err != nil {
		t.Fatal("disabled usage meters rejected absent data")
	}
	if b.State().TokensComplete {
		t.Fatal("missing usage reported as measured zero")
	}
	if b.State().ConsecutiveUnmetered != 1 {
		t.Fatal("absent usage did not count as unmetered")
	}
	if err := b.RecordUsage(Usage{}); err != nil {
		t.Fatal("second absent report stopped before the bound")
	}
	unavailable(t, b.RecordUsage(Usage{}), "tokens")
	if err := b.CheckRequest(b.State().Started); err == nil {
		t.Fatal("unmetered bound did not stick")
	}
	zero := tracker(t, &Policy{MaxTokens: number(1), MaxCostUSD: dollars(1)})
	if err := zero.RecordUsage(Usage{Tokens: number(0), CostUSD: dollars(0)}); err != nil {
		t.Fatal(err)
	}
	if !zero.State().TokensComplete || !zero.State().CostComplete {
		t.Fatal("explicit zero treated as missing")
	}
}
func TestInvalidUsageCannotRefundOrEraseOtherConsumption(t *testing.T) {
	b := tracker(t, nil)
	if err := b.RecordUsage(Usage{Tokens: number(10), CostUSD: dollars(.5)}); err != nil {
		t.Fatal(err)
	}
	if err := b.RecordUsage(Usage{Tokens: number(-10), CostUSD: dollars(.5)}); err != nil || b.State().ConsecutiveUnmetered != 1 {
		t.Fatalf("first malformed report stopped a non-strict turn: %+v %v", b.State(), err)
	}
	if err := b.RecordUsage(Usage{Tokens: number(-10), CostUSD: dollars(.5)}); err != nil {
		t.Fatal(err)
	}
	unavailable(t, b.RecordUsage(Usage{Tokens: number(-10), CostUSD: dollars(.5)}), "tokens")
	s := b.State()
	if s.ReportedTokens != 10 || s.RecordedCostUSD != 2 || s.TokensComplete {
		t.Fatalf("bad usage erased consumption: %+v", s)
	}
	disabled := tracker(t, &Policy{MaxTokens: number(0), MaxSessionTokens: number(0)})
	if err := disabled.RecordUsage(Usage{Tokens: number(-10), CostNotMetered: true}); err != nil || disabled.State().TokensComplete || disabled.State().ConsecutiveUnmetered != 1 {
		t.Fatalf("disabled token caps stopped on the first quarantined report: %+v %v", disabled.State(), err)
	}
	if err := disabled.RecordUsage(Usage{Tokens: number(-10), CostNotMetered: true}); err != nil {
		t.Fatal(err)
	}
	unavailable(t, disabled.RecordUsage(Usage{Tokens: number(-10), CostNotMetered: true}), "tokens")
	for _, bad := range []float64{-1, math.Inf(1), math.NaN()} {
		c := tracker(t, &Policy{MaxCostUSD: dollars(0), MaxSessionCostUSD: dollars(0)})
		if err := c.RecordUsage(Usage{Tokens: number(3), CostUSD: dollars(bad), CostNotMetered: true}); err != nil || c.State().ReportedTokens != 3 || c.State().ConsecutiveUnmetered != 0 {
			t.Fatalf("invalid price with no dollar cap stopped the meter: %+v %v", c.State(), err)
		}
		priced := tracker(t, &Policy{MaxTokens: number(0), MaxSessionTokens: number(0), MaxCostUSD: dollars(1)})
		if err := priced.RecordUsage(Usage{Tokens: number(3), CostUSD: dollars(bad)}); err != nil || priced.State().ConsecutiveUnmetered != 1 {
			t.Fatalf("first bad price stopped before the bound: %+v %v", priced.State(), err)
		}
		if err := priced.RecordUsage(Usage{Tokens: number(3), CostUSD: dollars(bad)}); err != nil {
			t.Fatal(err)
		}
		unavailable(t, priced.RecordUsage(Usage{Tokens: number(3), CostUSD: dollars(bad)}), "cost_usd")
	}
	c := tracker(t, &Policy{MaxToolCalls: number(0)})
	if err := c.ReserveTools(math.MaxInt64); err != nil {
		t.Fatal(err)
	}
	if err := c.ReserveTools(1); err == nil || c.State().ToolCalls != math.MaxInt64 {
		t.Fatal("tool count overflowed")
	}
	d := tracker(t, &Policy{MaxTokens: number(0), MaxSessionTokens: number(0)})
	if err := d.RecordUsage(Usage{Tokens: number(math.MaxInt64), CostNotMetered: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordUsage(Usage{Tokens: number(1), CostNotMetered: true}); err != nil || d.State().TokensComplete || d.State().ConsecutiveUnmetered != 1 {
		t.Fatalf("disabled caps treated overflow as an immediate stop: %+v %v", d.State(), err)
	}
	if err := d.RecordUsage(Usage{Tokens: number(1), CostNotMetered: true}); err != nil {
		t.Fatal(err)
	}
	unavailable(t, d.RecordUsage(Usage{Tokens: number(1), CostNotMetered: true}), "tokens")
}

func TestDecimalCostBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cap   float64
		costs []float64
	}{
		{"tenths", 1, []float64{.1, .1, .1, .1, .1, .1, .1, .1, .1, .1}},
		{"mixed", .3, []float64{.1, .2}},
		{"tiny", 3e-20, []float64{1e-20, 2e-20}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tracker(t, &Policy{MaxCostUSD: dollars(tc.cap)})
			for _, cost := range tc.costs {
				if err := b.CheckRequest(b.State().Started); err != nil {
					t.Fatal("stopped before cap:", err)
				}
				if err := b.RecordUsage(Usage{CostUSD: dollars(cost), CostNotMetered: true}); err != nil {
					t.Fatal("rejected exact-cap response:", err)
				}
			}
			if b.State().RecordedCostUSD != tc.cap {
				t.Fatalf("cost=%g want %g", b.State().RecordedCostUSD, tc.cap)
			}
			exhausted(t, b.CheckRequest(b.State().Started), "cost_usd")
			exhausted(t, b.RecordUsage(Usage{CostUSD: dollars(math.SmallestNonzeroFloat64), CostNotMetered: true}), "cost_usd")
		})
	}
}

func TestIncompleteUsageStillStopsAtTheRecordedCost(t *testing.T) {
	b := tracker(t, &Policy{MaxCostUSD: dollars(1)})
	if err := b.RecordUsage(Usage{CostUSD: dollars(.25)}); err != nil {
		t.Fatal(err)
	}
	if err := b.RecordUsage(Usage{Tokens: number(1), CostNotMetered: true}); err != nil || !b.State().LowerBound || !b.State().CostCapEnforced {
		t.Fatalf("a missing price disabled a schedule that can still grow: %+v %v", b.State(), err)
	}
	exhausted(t, b.RecordUsage(Usage{CostUSD: dollars(1), CostNotMetered: true}), "cost_usd")
	session := tracker(t, &Policy{MaxSessionCostUSD: dollars(1)})
	if err := session.SeedSessionUsage(0, big.NewRat(3, 4), true, false); err != nil {
		t.Fatal(err)
	}
	exhausted(t, session.RecordUsage(Usage{CostUSD: dollars(.5), CostNotMetered: true}), "session_cost_usd")
}

func TestExactPriceAmountsAreCopiedAndNeverRoundedForEnforcement(t *testing.T) {
	b := tracker(t, &Policy{MaxCostUSD: dollars(.11)})
	cost := big.NewRat(11, 100)
	if err := b.RecordUsage(Usage{ExactCostUSD: cost}); err != nil {
		t.Fatal(err)
	}
	cost.SetInt64(100)
	if b.State().RecordedCostUSD != .11 {
		t.Fatal("caller mutation changed recorded cost")
	}
	exhausted(t, b.CheckRequest(b.State().Started), "cost_usd")
	tiny, _ := new(big.Rat).SetString("1e-300")
	exhausted(t, b.RecordUsage(Usage{ExactCostUSD: tiny}), "cost_usd")
	for _, u := range []Usage{{ExactCostUSD: big.NewRat(-1, 10)}, {CostUSD: dollars(1), ExactCostUSD: big.NewRat(1, 1)}} {
		c := tracker(t, &Policy{MaxTokens: number(0), MaxSessionTokens: number(0), MaxCostUSD: dollars(1)})
		for range MaxConsecutiveUnmetered {
			if err := c.RecordUsage(u); err != nil {
				t.Fatal(err)
			}
		}
		unavailable(t, c.RecordUsage(u), "cost_usd")
		if c.State().CostComplete || c.State().RecordedCostUSD != 0 {
			t.Fatal("invalid cost accepted")
		}
	}
}

func TestConsecutiveUnmeteredAttemptsStopAndReset(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   *Policy
		bad      Usage
		resource string
	}{
		{"missing with defaults", nil, Usage{}, "tokens"},
		{"malformed with defaults", nil, Usage{Tokens: number(-1), CostNotMetered: true}, "tokens"},
		{"missing with every cap disabled", &Policy{MaxTokens: number(0), MaxSessionTokens: number(0), MaxCostUSD: dollars(0), MaxSessionCostUSD: dollars(0)}, Usage{}, "tokens"},
		{"malformed with every cap disabled", &Policy{MaxTokens: number(0), MaxSessionTokens: number(0), MaxCostUSD: dollars(0), MaxSessionCostUSD: dollars(0)}, Usage{Tokens: number(-1), CostNotMetered: true}, "tokens"},
		{"malformed price", &Policy{MaxTokens: number(0), MaxSessionTokens: number(0), MaxCostUSD: dollars(1)}, Usage{Tokens: number(1), CostUSD: dollars(-1)}, "cost_usd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tracker(t, tc.policy)
			for i := 1; i <= MaxConsecutiveUnmetered; i++ {
				if err := b.RecordUsage(tc.bad); err != nil {
					t.Fatalf("attempt %d stopped early: %v", i, err)
				}
				if b.State().ConsecutiveUnmetered != i || (tc.resource == "tokens" && b.State().TokensComplete) {
					t.Fatalf("streak=%+v want %d", b.State(), i)
				}
			}
			unavailable(t, b.RecordUsage(tc.bad), tc.resource)
			if err := b.CheckRequest(b.State().Started); err == nil {
				t.Fatal("bound did not block the next request")
			}
		})
	}
	reset := tracker(t, nil)
	for range MaxConsecutiveUnmetered {
		if err := reset.RecordUsage(Usage{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := reset.RecordUsage(Usage{Tokens: number(1), CostUSD: dollars(0)}); err != nil || reset.State().ConsecutiveUnmetered != 0 {
		t.Fatalf("complete report did not reset the streak: %+v %v", reset.State(), err)
	}
	if err := reset.RecordUsage(Usage{}); err != nil {
		t.Fatal("streak survived a complete report")
	}
	failed := tracker(t, nil)
	for range MaxConsecutiveUnmetered {
		if err := failed.RecordUsage(Usage{}); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		if err := failed.RecordUsage(Usage{FailedAttempt: true, CostNotMetered: true}); err != nil || failed.State().ConsecutiveUnmetered != MaxConsecutiveUnmetered {
			t.Fatalf("a failed attempt reset the streak: %+v %v", failed.State(), err)
		}
	}
	unavailable(t, failed.RecordUsage(Usage{}), "tokens")
	partial := tracker(t, nil)
	for range MaxConsecutiveUnmetered {
		if err := partial.RecordUsage(Usage{Tokens: number(2), TokensPartial: true, CostNotMetered: true}); err != nil {
			t.Fatal(err)
		}
	}
	unavailable(t, partial.RecordUsage(Usage{Tokens: number(2), TokensPartial: true, CostNotMetered: true}), "tokens")
	if partial.State().ReportedTokens != int64(2*(MaxConsecutiveUnmetered+1)) {
		t.Fatal("partial subtotal was dropped")
	}
	overflow := tracker(t, &Policy{MaxTokens: number(0), MaxSessionTokens: number(0)})
	if err := overflow.RecordUsage(Usage{Tokens: number(math.MaxInt64 - 1), CostNotMetered: true}); err != nil {
		t.Fatal(err)
	}
	for range MaxConsecutiveUnmetered {
		if err := overflow.RecordUsage(Usage{Tokens: number(2), TokensPartial: true, CostNotMetered: true}); err != nil {
			t.Fatal(err)
		}
	}
	unavailable(t, overflow.RecordUsage(Usage{Tokens: number(2), TokensPartial: true, CostNotMetered: true}), "tokens")
	if overflow.State().ReportedTokens != math.MaxInt64-1 {
		t.Fatal("an overflowing partial report changed the total")
	}
	strict := tracker(t, &Policy{MaxTokens: number(1), StrictMetering: boolPtr(true)})
	unavailable(t, strict.RecordUsage(Usage{}), "tokens")
	strictBad := tracker(t, &Policy{MaxCostUSD: dollars(0), MaxSessionCostUSD: dollars(0), StrictMetering: boolPtr(true)})
	unavailable(t, strictBad.RecordUsage(Usage{Tokens: number(-1), CostNotMetered: true}), "tokens")
}
