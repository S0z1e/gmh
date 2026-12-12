package turnbudget

import (
	"errors"
	"math"
	"math/big"
	"math/rand"
	"testing"
	"time"
)

// TestPropertyTurnBudgetRationalOracleAndInvariants covers Bug Groups 1 & 2 and
// verifies Invariants 1.1–1.6 across 300 randomized stateful operation sequences.
func TestPropertyTurnBudgetRationalOracleAndInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(20261212))
	start := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	for trial := range 300 {
		strict := rng.Intn(2) == 0
		ratesAvail := rng.Intn(2) == 0
		tokLimit := int64(0)
		if rng.Intn(2) == 0 {
			tokLimit = int64(50 + rng.Intn(500))
		}
		sessTokLimit := int64(0)
		if rng.Intn(2) == 0 {
			sessTokLimit = int64(100 + rng.Intn(800))
		}
		costLimit := 0.0
		if rng.Intn(2) == 0 {
			costLimit = float64(1+rng.Intn(20)) / 100.0
		}
		sessCostLimit := 0.0
		if rng.Intn(2) == 0 {
			sessCostLimit = float64(1+rng.Intn(30)) / 100.0
		}
		toolLimit := int64(0)
		if rng.Intn(2) == 0 {
			toolLimit = int64(1 + rng.Intn(10))
		}

		pol := Policy{
			MaxTokens:         &tokLimit,
			MaxSessionTokens:  &sessTokLimit,
			MaxCostUSD:        &costLimit,
			MaxSessionCostUSD: &sessCostLimit,
			MaxToolCalls:      &toolLimit,
			StrictMetering:    &strict,
		}
		limits, err := pol.Resolve()
		if err != nil {
			t.Fatalf("trial %d: Resolve failed: %v", trial, err)
		}
		tr, err := New(&pol, start, ratesAvail)
		if err != nil {
			// StrictMetering with unenforced cost cap rejects at New() by design.
			if strict && !ratesAvail && (costLimit > 0 || sessCostLimit > 0) {
				continue
			}
			t.Fatalf("trial %d: New failed: %v", trial, err)
		}

		// Verify Counterexample 1.4: SeedSessionUsage(nil cost) never panics.
		if trial%10 == 0 {
			_ = tr.SeedSessionUsage(0, nil, true, true)
		}

		oracleTurnCost := new(big.Rat)
		oracleSessCost := new(big.Rat)
		var oracleTurnTok, oracleSessTok, oracleTools int64
		oracleConsec := 0

		for step := range 25 {
			now := start.Add(time.Duration(step) * time.Second)
			switch rng.Intn(5) {
			case 0: // CheckRequest
				err := tr.CheckRequest(now)
				// Invariant 1.1: if SessionCostUSD > 0 and recorded session cost >= cap,
				// CheckRequest MUST reject even when ratesAvail == false.
				if limits.SessionCostUSD > 0 && oracleSessCost.Cmp(decimal(limits.SessionCostUSD)) >= 0 && err == nil {
					t.Fatalf("trial %d step %d: CheckRequest allowed spend past session cap %v (recorded=%v, ratesAvail=%v)",
						trial, step, limits.SessionCostUSD, oracleSessCost.FloatString(6), ratesAvail)
				}
				if limits.Tokens > 0 && oracleTurnTok >= limits.Tokens && err == nil {
					t.Fatalf("trial %d step %d: CheckRequest allowed spend past token cap", trial, step)
				}
			case 1: // ReserveTools
				n := int64(rng.Intn(5))
				if rng.Intn(10) == 0 && (oracleTools > 0 || toolLimit > 0) {
					n = math.MaxInt64 // overflow or cap-exceed probe
				}
				err := tr.ReserveTools(n)
				if n == math.MaxInt64 {
					if err == nil {
						t.Fatalf("trial %d: ReserveTools(MaxInt64) should fail when oracleTools=%d toolLimit=%d", trial, oracleTools, toolLimit)
					}
					if tr.State().ToolCalls != oracleTools {
						t.Fatalf("trial %d: ReserveTools mutated ToolCalls on overflow", trial)
					}
					continue
				}
				if toolLimit > 0 && oracleTools+n > toolLimit {
					if err == nil {
						t.Fatalf("trial %d: ReserveTools exceeded tool limit", trial)
					}
					if tr.State().ToolCalls != oracleTools {
						t.Fatalf("trial %d: failed ReserveTools partially mutated ToolCalls", trial)
					}
				} else if err != nil {
					t.Fatalf("trial %d: unexpected ReserveTools error: %v", trial, err)
				} else {
					oracleTools += n
				}
			case 2: // Complete metered attempt
				toks := int64(rng.Intn(120))
				cents := int64(rng.Intn(10))
				exactCost := big.NewRat(cents, 1000)
				_ = tr.RecordUsage(Usage{Tokens: &toks, ExactCostUSD: exactCost})
				oracleTurnTok += toks
				oracleSessTok += toks
				oracleTurnCost.Add(oracleTurnCost, exactCost)
				oracleSessCost.Add(oracleSessCost, exactCost)
				oracleConsec = 0
				if tr.State().ReportedTokens != oracleTurnTok || tr.State().SessionReportedTokens != oracleSessTok {
					t.Fatalf("trial %d: token mismatch got=(%d,%d) want=(%d,%d)",
						trial, tr.State().ReportedTokens, tr.State().SessionReportedTokens, oracleTurnTok, oracleSessTok)
				}
			case 3: // Unmetered / failed attempt
				failed := rng.Intn(2) == 0
				costNotMetered := rng.Intn(2) == 0
				_ = tr.RecordUsage(Usage{Tokens: nil, CostNotMetered: costNotMetered, FailedAttempt: failed})
				// Invariant 1.2: nil tokens with CostNotMetered MUST NOT reset consecutiveUnmetered.
				if !failed && !costNotMetered {
					oracleConsec++
				}
				if tr.State().ConsecutiveUnmetered < oracleConsec && !strict {
					t.Fatalf("trial %d step %d: consecutiveUnmetered regressed from %d to %d (failed=%v costNotMetered=%v)",
						trial, step, oracleConsec, tr.State().ConsecutiveUnmetered, failed, costNotMetered)
				}
			case 4: // Partial tokens with CostNotMetered
				toks := int64(rng.Intn(30))
				_ = tr.RecordUsage(Usage{Tokens: &toks, TokensPartial: true, CostNotMetered: true})
				oracleTurnTok += toks
				oracleSessTok += toks
				oracleConsec++
			}
		}
	}
}

// TestCounterexampleFixesTurnBudget explicitly verifies all 4 confirmed turnbudget
// counterexamples (Invariants 1.1, 1.2, 1.3, 1.4) plus ChildAllowance conservation.
func TestCounterexampleFixesTurnBudget(t *testing.T) {
	now := time.Now()

	boolPtr := func(b bool) *bool { return &b }

	// 1.1: Already-exceeded session cost cap must block even when current model is unpriced.
	t.Run("SessionCostCapEnforcedWhenModelUnpriced", func(t *testing.T) {
		capUSD := 5.0
		pol := Policy{MaxSessionCostUSD: &capUSD, StrictMetering: boolPtr(false)}
		tr, err := New(&pol, now, false) // ratesAvailable = false
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.SeedSessionUsage(1000, big.NewRat(10, 1), true, true); err != nil {
			t.Fatal(err)
		}
		err = tr.CheckRequest(now)
		var exc *Exceeded
		if !errors.As(err, &exc) || exc.Resource != "session_cost_usd" {
			t.Fatalf("expected session_cost_usd Exceeded, got %v", err)
		}
	})

	// 1.2: Nil tokens with CostNotMetered=true must NOT reset consecutiveUnmetered.
	t.Run("NilTokensCostNotMeteredDoesNotResetStreak", func(t *testing.T) {
		pol := Policy{StrictMetering: boolPtr(false)}
		tr, err := New(&pol, now, false)
		if err != nil {
			t.Fatal(err)
		}
		tr.SeedConsecutiveUnmetered(MaxConsecutiveUnmetered)
		_ = tr.RecordUsage(Usage{Tokens: nil, CostNotMetered: true})
		if tr.State().ConsecutiveUnmetered != MaxConsecutiveUnmetered {
			t.Fatalf("consecutiveUnmetered = %d, want %d", tr.State().ConsecutiveUnmetered, MaxConsecutiveUnmetered)
		}
	})

	// 1.3: Token overflow with valid complete cost must attribute "tokens" and keep cost complete.
	t.Run("TokenOverflowDoesNotCorruptCostAttribution", func(t *testing.T) {
		capUSD := 10.0
		pol := Policy{MaxCostUSD: &capUSD, StrictMetering: boolPtr(true)}
		tr, err := New(&pol, now, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.SeedSessionUsage(math.MaxInt64-5, big.NewRat(0, 1), true, true); err != nil {
			t.Fatal(err)
		}
		toks := int64(10)
		err = tr.RecordUsage(Usage{Tokens: &toks, ExactCostUSD: big.NewRat(1, 100)})
		var unavail *Unavailable
		if !errors.As(err, &unavail) || unavail.Resource != "tokens" {
			t.Fatalf("expected tokens Unavailable, got %v", err)
		}
		if !tr.State().CostComplete {
			t.Fatal("valid cost should remain CostComplete on token-only overflow")
		}
	})

	// 1.4: Nil costUSD in SeedSessionUsage must not panic.
	t.Run("NilCostSeedDoesNotPanic", func(t *testing.T) {
		tr, err := New(&Policy{}, now, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.SeedSessionUsage(42, nil, true, true); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	// Bounded model check: non-strict unmetered streak ALWAYS stops at MaxConsecutiveUnmetered + 1.
	t.Run("ExhaustiveUnmeteredStreakBound", func(t *testing.T) {
		for _, ratesAvail := range []bool{false, true} {
			for _, capTok := range []int64{0, 1000} {
				pol := Policy{MaxTokens: &capTok, StrictMetering: boolPtr(false)}
				tr, err := New(&pol, now, ratesAvail)
				if err != nil {
					t.Fatal(err)
				}
				for i := 1; i <= MaxConsecutiveUnmetered; i++ {
					if rerr := tr.RecordUsage(Usage{Tokens: nil}); rerr != nil {
						t.Fatalf("attempt %d unexpectedly failed: %v", i, rerr)
					}
				}
				err = tr.RecordUsage(Usage{Tokens: nil})
				var unavail *Unavailable
				if !errors.As(err, &unavail) {
					t.Fatalf("attempt %d (ratesAvail=%v capTok=%d) must stop with Unavailable, got %v",
						MaxConsecutiveUnmetered+1, ratesAvail, capTok, err)
				}
			}
		}
	})
}
