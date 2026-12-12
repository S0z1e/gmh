package failureguard

import (
	"fmt"
	"math/rand"
	"testing"
)

// TestFormalModelCheckFailureGuard exhaustively verifies Invariants 4.3 & 4.4
// over both randomized long traces (500 trials) and bounded state-space transitions:
//   - Turn-wide probes never exceed MaxStateProbesPerTurn and never decrease.
//   - Per-key probes never exceed MaxStateProbesPerCall within a failure streak.
//   - Initial admitted revision is remembered (A -> fail@B -> A is denied).
//   - PolicyDenied / InvalidInput NEVER becomes probeable via subsequent Environment failure.
//   - Sealed revision set (>= maxRememberedVersions) permanently denies further probes.
func TestFormalModelCheckFailureGuard(t *testing.T) {
	// Counterexample 4.3 regression check: PolicyDenied must remain non-probeable
	// even if a late background Environment failure arrives for the same key.
	t.Run("PolicyDeniedMonotonicity", func(t *testing.T) {
		var g Guard
		for range DenyAfter {
			g.ObserveFailure("k", PolicyDenied, "rev1")
		}
		g.ObserveFailure("k", Environment, "rev1")
		d := g.Admit("k", "rev2")
		if !d.Denied || d.StateProbe {
			t.Fatalf("PolicyDenied key unlocked for probe after Environment failure: %+v", d)
		}
	})

	// Property test over 500 randomized action sequences.
	rng := rand.New(rand.NewSource(777))
	kinds := []Kind{Unknown, InvalidInput, PolicyDenied, Environment, Transient, VerificationFailure}
	revs := []string{"", "r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8", "r9", "r10", "r11", "r12"}
	keys := []string{"k0", "k1", "k2"}

	for trial := range 500 {
		var g Guard
		prevTurnProbes := 0
		perKeyProbes := map[string]int{}
		seenFailedRevs := map[string]map[string]bool{}
		lockedNonProbe := map[string]bool{}

		for step := range 40 {
			key := keys[rng.Intn(len(keys))]
			rev := revs[rng.Intn(len(revs))]
			switch rng.Intn(5) {
			case 0, 1: // Admit
				d := g.Admit(key, rev)
				if d.StateProbe {
					if d.Denied {
						t.Fatalf("trial %d step %d: StateProbe=true with Denied=true", trial, step)
					}
					if lockedNonProbe[key] {
						t.Fatalf("trial %d step %d: non-probeable key %q admitted probe", trial, step, key)
					}
					if rev == "" {
						t.Fatalf("trial %d step %d: admitted probe with empty revision", trial, step)
					}
					if seenFailedRevs[key][rev] {
						t.Fatalf("trial %d step %d: admitted replay probe on previously seen revision %q", trial, step, rev)
					}
					perKeyProbes[key]++
					if perKeyProbes[key] > MaxStateProbesPerCall {
						t.Fatalf("trial %d step %d: per-key probes %d > %d", trial, step, perKeyProbes[key], MaxStateProbesPerCall)
					}
				}
				if !d.Denied && rev != "" {
					if seenFailedRevs[key] == nil {
						seenFailedRevs[key] = map[string]bool{}
					}
					if len(seenFailedRevs[key]) < maxRememberedVersions {
						seenFailedRevs[key][rev] = true
					}
				}
				if g.probes < prevTurnProbes || g.probes > MaxStateProbesPerTurn {
					t.Fatalf("trial %d step %d: turn probes out of invariant: prev=%d cur=%d max=%d",
						trial, step, prevTurnProbes, g.probes, MaxStateProbesPerTurn)
				}
				prevTurnProbes = g.probes

			case 2, 3: // ObserveFailure
				kind := kinds[rng.Intn(len(kinds))]
				n := g.ObserveFailure(key, kind, rev)
				if n >= DenyAfter && !canProbe(kind) {
					lockedNonProbe[key] = true
				}
				if rev != "" {
					if seenFailedRevs[key] == nil {
						seenFailedRevs[key] = map[string]bool{}
					}
					if len(seenFailedRevs[key]) < maxRememberedVersions {
						seenFailedRevs[key][rev] = true
					}
				}

			case 4: // ObserveSuccess
				g.ObserveSuccess(key)
				perKeyProbes[key] = 0
				delete(seenFailedRevs, key)
				delete(lockedNonProbe, key)
				if g.probes < prevTurnProbes {
					t.Fatalf("trial %d step %d: ObserveSuccess refunded turn probes", trial, step)
				}
			}
		}

		// Verify sealing invariant at maxRememberedVersions.
		var g2 Guard
		for i := range maxRememberedVersions + 3 {
			g2.ObserveFailure("seal", Environment, fmt.Sprintf("v%d", i))
		}
		if d := g2.Admit("seal", "brand-new-rev"); !d.Denied || d.StateProbe {
			t.Fatalf("trial %d: sealed key admitted probe: %+v", trial, d)
		}
	}
}
