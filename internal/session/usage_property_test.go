package session

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"minimalharness/internal/llm"
)

// TestPropertyUsageChainAndCarryForwardInvariants covers Bug Groups 5 & 6 and
// verifies Invariants 6.2, 6.3, 6.4.
func TestPropertyUsageChainAndCarryForwardInvariants(t *testing.T) {
	// 6.4: sealUsageRecord / unwrapUsageRecord round-trips ANY valid JSON,
	// including non-canonical whitespace and HTML characters (<, >, &), and
	// detects single-byte tampering.
	t.Run("SealUnwrapRoundTripAndTamperDetection", func(t *testing.T) {
		rng := rand.New(rand.NewSource(101))
		specials := []string{"<script>", "a & b > c", "plain", "  spaces  ", "unicode-日本語"}
		prev := ""
		for seq := int64(1); seq <= 200; seq++ {
			payload := fmt.Sprintf("  { \"id\": \"att-%d\", \"note\": %q, \"n\": %d }  ",
				seq, specials[rng.Intn(len(specials))], rng.Intn(10000))
			sealed, digest, err := sealUsageRecord([]byte(payload), seq, prev)
			if err != nil {
				t.Fatalf("seq %d: sealUsageRecord failed: %v", seq, err)
			}
			rec, chain, gotDigest, err := unwrapUsageRecord(sealed)
			if err != nil {
				t.Fatalf("seq %d: unwrapUsageRecord failed for %s: %v", seq, payload, err)
			}
			if gotDigest != digest || chain == nil || chain.Sequence != seq || chain.Previous != prev {
				t.Fatalf("seq %d: chain metadata mismatch", seq)
			}
			if !json.Valid(rec) {
				t.Fatalf("seq %d: unwrapped record invalid JSON", seq)
			}
			if err := linkUsageChain(chain, seq, prev, seq > 1); err != nil {
				t.Fatalf("seq %d: linkUsageChain failed: %v", seq, err)
			}
			// Flip a byte inside the record field to prove tamper detection.
			tampered := append([]byte(nil), sealed...)
			idx := len(tampered) - 5
			if tampered[idx] == 'a' {
				tampered[idx] = 'b'
			} else {
				tampered[idx] = 'a'
			}
			if _, _, _, terr := unwrapUsageRecord(tampered); terr == nil {
				t.Fatalf("seq %d: tampered sealed record passed unwrapUsageRecord", seq)
			}
			prev = digest
		}
	})

	// 6.2: UsageCarryForward.validate prevents signed int overflow & negative UnpricedAttempts().
	t.Run("CarryForwardValidateOverflowSafe", func(t *testing.T) {
		cf := UsageCarryForward{
			QuarantinedFile:  "usage-old.jsonl",
			Attempts:         math.MaxInt,
			PricedAttempts:   math.MaxInt,
			RejectedAttempts: 1,
		}
		if err := cf.validate(); err == nil {
			t.Fatal("UsageCarryForward.validate bypassed by signed int overflow")
		}
		rng := rand.New(rand.NewSource(202))
		for range 500 {
			c := UsageCarryForward{
				QuarantinedFile:    "q.jsonl",
				Attempts:           rng.Intn(100),
				InvalidAttempts:    rng.Intn(120),
				UnreportedAttempts: rng.Intn(120),
				PartialAttempts:    rng.Intn(120),
				PricedAttempts:     rng.Intn(120),
				RejectedAttempts:   rng.Intn(120),
				TransientAttempts:  rng.Intn(120),
				TrailingTokenGaps:  rng.Intn(120),
				TrailingUnpriced:   rng.Intn(120),
			}
			if err := c.validate(); err == nil {
				var totals UsageTotals
				if err := totals.addCarryForward(&c); err != nil {
					t.Fatalf("valid carry-forward rejected by addCarryForward: %v", err)
				}
				if totals.UnpricedAttempts() < 0 {
					t.Fatalf("negative UnpricedAttempts()=%d from valid carry-forward %+v", totals.UnpricedAttempts(), c)
				}
			}
		}
	})

	// 6.3: carryForwardMatches checks EVERY single field of UsageCarryForward.
	t.Run("CarryForwardMatchesEveryField", func(t *testing.T) {
		base := UsageCarryForward{
			QuarantinedFile:    "q.jsonl",
			DamageReason:       "corrupt",
			Attempts:           5,
			InvalidAttempts:    1,
			UnreportedAttempts: 1,
			PartialAttempts:    1,
			PricedAttempts:     2,
			RejectedAttempts:   1,
			TransientAttempts:  1,
			TrailingTokenGaps:  2,
			TrailingUnpriced:   3,
			Usage: llm.Usage{
				PromptTokens:              10,
				CachedTokens:              4,
				CacheWriteTokens:          2,
				CompletionTokens:          8,
				TotalTokens:               18,
				ReasoningTokens:           3,
				CacheUsageReported:        true,
				CacheUsageSource:          "prompt_tokens_details.cached_tokens",
				CacheReportedPromptTokens: 10,
			},
			EstimateUSD:        1.25,
			ExactEstimateUSD:   "5/4",
			LowerBound:         true,
			LowerBoundAccepted: true,
			HealthyOverride:    false,
		}
		if !carryForwardMatches(&base, &base) {
			t.Fatal("identical carry-forward did not match")
		}
		// Mutate every exported top-level field via reflection and assert mismatch.
		rv := reflect.ValueOf(base)
		rt := rv.Type()
		for i := range rt.NumField() {
			mut := base
			f := reflect.ValueOf(&mut).Elem().Field(i)
			switch f.Kind() {
			case reflect.String:
				f.SetString(f.String() + "_diff")
			case reflect.Int:
				f.SetInt(f.Int() + 1)
			case reflect.Float64:
				f.SetFloat(f.Float() + 1)
			case reflect.Bool:
				f.SetBool(!f.Bool())
			case reflect.Struct:
				u := mut.Usage
				u.CachedTokens++
				mut.Usage = u
			}
			if carryForwardMatches(&base, &mut) {
				t.Fatalf("carryForwardMatches ignored mutation of field %s", rt.Field(i).Name)
			}
		}
	})

	// Torn-tail recovery property (Bug Group 6): any valid prefix followed by arbitrary
	// partial/corrupt bytes recovers the exact valid prefix without touching siblings.
	t.Run("PropertyTornTailPreservesExactPrefix", func(t *testing.T) {
		dir := t.TempDir()
		rng := rand.New(rand.NewSource(303))
		for trial := range 50 {
			path := filepath.Join(dir, fmt.Sprintf("sess-%02d.jsonl", trial))
			sibling := filepath.Join(dir, fmt.Sprintf("sess-%02d-other.jsonl", trial))
			if err := os.WriteFile(sibling, []byte(`{"role":"user","content":"sibling"}`+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			nValid := 1 + rng.Intn(8)
			var prefix strings.Builder
			for i := range nValid {
				b, _ := json.Marshal(llm.Message{Role: "user", Content: fmt.Sprintf("msg-%d-%d", trial, i)})
				prefix.Write(b)
				prefix.WriteByte('\n')
			}
			torn := strings.Repeat("{corrupt", 1+rng.Intn(20))
			if err := os.WriteFile(path, []byte(prefix.String()+torn), 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			err = recoverTail(f, nil)
			_ = f.Close()
			if err != nil {
				t.Fatalf("trial %d: recoverTail: %v", trial, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != prefix.String() {
				t.Fatalf("trial %d: recovered prefix mismatch", trial)
			}
			sibAfter, err := os.ReadFile(sibling)
			if err != nil || !strings.Contains(string(sibAfter), "sibling") {
				t.Fatalf("trial %d: sibling session disturbed", trial)
			}
		}
	})
}
