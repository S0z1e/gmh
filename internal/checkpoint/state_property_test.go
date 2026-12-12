package checkpoint

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// referenceEvictOneOldest is the naive O(K * StateSize) step-by-step reference
// specification used to prove our O(log K) binary-searched tier evictor is
// 100% bit-for-bit equivalent.
func referenceEncodeWithEviction(s State, maxBytes int, evictConstraints bool) ([]byte, EvictionStats, error) {
	s = Clone(s)
	ensureFailureSeqs(s.Failures)
	if err := s.validateStructure(); err != nil {
		return nil, EvictionStats{}, err
	}
	var stats EvictionStats
	for {
		encoded, err := encodeWithinLimit(&s, maxBytes)
		if err == nil {
			return encoded, stats, nil
		}
		evicted := false
		if len(s.Artifacts) > 0 {
			s.Artifacts = s.Artifacts[1:]
			recordEviction(&s, &stats, func(e *EvictionStats) { e.Artifacts++ })
			evicted = true
		} else {
			for i, j := range s.Jobs {
				if j.Status == Done && j.Delivered {
					s.Jobs = append(s.Jobs[:i], s.Jobs[i+1:]...)
					recordEviction(&s, &stats, func(e *EvictionStats) { e.Jobs++ })
					evicted = true
					break
				}
			}
			if !evicted {
				for i, j := range s.Jobs {
					if j.Status == Done || j.Status == Unknown {
						s.Jobs = append(s.Jobs[:i], s.Jobs[i+1:]...)
						recordEviction(&s, &stats, func(e *EvictionStats) { e.Jobs++ })
						evicted = true
						break
					}
				}
			}
			if !evicted && len(s.Decisions) > 0 {
				s.Decisions = s.Decisions[1:]
				recordEviction(&s, &stats, func(e *EvictionStats) { e.Decisions++ })
				evicted = true
			}
			if !evicted && compactOneFailure(&s, &stats) {
				evicted = true
			}
			if !evicted && evictConstraints && evictOneOldestConstraint(&s, &stats) {
				evicted = true
			}
		}
		if !evicted {
			return nil, stats, err
		}
	}
}

// TestPropertyCheckpointBinarySearchEvictionEquivalence proves our fast O(log K)
// eviction matches the step-by-step reference specification bit-for-bit across
// 100 randomized states spanning all 6 eviction tiers.
func TestPropertyCheckpointBinarySearchEvictionEquivalence(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	baseTime := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	for trial := range 100 {
		s := State{Version: Version}
		active := Text{Source: "task:active", Content: "finish the job"}
		s.ActiveTask = &active
		s.Constraints = append(s.Constraints, active)
		for i := range rng.Intn(6) {
			s.Constraints = append(s.Constraints, Text{
				Source:  fmt.Sprintf("con:%d:%d", trial, i),
				Content: fmt.Sprintf("constraint %d %s", i, strings.Repeat("c", 20+rng.Intn(120))),
			})
		}
		for i := range rng.Intn(25) {
			s.Artifacts = append(s.Artifacts, Artifact{
				Kind:   "workspace_path",
				Path:   fmt.Sprintf("dir/file_%02d_%s.go", i, strings.Repeat("a", 10+rng.Intn(80))),
				Source: fmt.Sprintf("art:%d:%d", trial, i),
			})
		}
		for i := range rng.Intn(12) {
			code := 0
			st := Done
			deliv := i%3 == 0
			switch i % 4 {
			case 0:
				st = Running
				deliv = false
			case 1:
				st = Unknown
				deliv = false
			}
			job := Job{
				ID:        fmt.Sprintf("job-%d", i),
				Started:   baseTime.Add(time.Duration(i) * time.Second),
				Command:   fmt.Sprintf("cmd %d %s", i, strings.Repeat("j", 20+rng.Intn(60))),
				Status:    st,
				Delivered: deliv,
			}
			if st == Done {
				job.ExitCode = &code
			}
			s.Jobs = append(s.Jobs, job)
		}
		for i := range rng.Intn(20) {
			s.Decisions = append(s.Decisions, Text{
				Source:  fmt.Sprintf("dec:%d:%d", trial, i),
				Content: fmt.Sprintf("decision %d %s", i, strings.Repeat("d", 30+rng.Intn(150))),
			})
		}
		for i := range rng.Intn(8) {
			ex, _ := Observe(fmt.Sprintf("err %d %s", i, strings.Repeat("f", 20+rng.Intn(80))), 256)
			s.Failures = append(s.Failures, Failure{
				Fingerprint: fmt.Sprintf("fp:%d:%d", trial, i),
				Source:      fmt.Sprintf("fsrc:%d:%d", trial, i),
				Tool:        "bash",
				Command:     fmt.Sprintf("go test %d", i),
				Output:      ex,
				Interrupted: i%2 == 0,
			})
		}

		maxBytes := 1500 + rng.Intn(6000)
		evictConstraints := rng.Intn(2) == 0

		refBytes, refStats, refErr := referenceEncodeWithEviction(s, maxBytes, evictConstraints)
		fastState := Clone(s)
		ensureFailureSeqs(fastState.Failures)
		var fastStats EvictionStats
		fastBytes, fastErr := encodeWithEviction(&fastState, maxBytes, &fastStats, evictConstraints)

		if (refErr == nil) != (fastErr == nil) {
			t.Fatalf("trial %d: err mismatch ref=%v fast=%v", trial, refErr, fastErr)
		}
		if refErr != nil {
			continue
		}
		if !bytes.Equal(refBytes, fastBytes) {
			t.Fatalf("trial %d: byte mismatch between reference and fast evictor\nrefStats=%+v\nfastStats=%+v", trial, refStats, fastStats)
		}
		if refStats != fastStats {
			t.Fatalf("trial %d: stats mismatch ref=%+v fast=%+v", trial, refStats, fastStats)
		}
		// Lossless round-trip check
		decoded, err := Decode(fastBytes)
		if err != nil {
			t.Fatalf("trial %d: Decode failed: %v", trial, err)
		}
		reencoded, err := Encode(decoded)
		if err != nil || !bytes.Equal(reencoded, fastBytes) {
			t.Fatalf("trial %d: round-trip mismatch err=%v", trial, err)
		}
	}
}

// TestPropertyCheckpointUnresolvedFailurePreservation covers Bug Group 3:
// unresolved failures are NEVER silently dropped across random merges,
// resolutions, and tight summary budgets.
func TestPropertyCheckpointUnresolvedFailurePreservation(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	for trial := range 60 {
		var st State
		unresolved := map[string]bool{}
		for step := range 25 {
			var d Delta
			fp := fmt.Sprintf("fp:%02d", rng.Intn(12))
			if rng.Intn(3) == 0 && len(unresolved) > 0 {
				d.ResolvedFailures = []string{fp}
				delete(unresolved, fp)
			} else {
				ex, _ := Observe(fmt.Sprintf("fail step %d %s", step, strings.Repeat("e", 30+rng.Intn(150))), 256)
				d.Failures = []Failure{{
					Fingerprint: fp,
					Source:      fmt.Sprintf("src:%d:%d", trial, step),
					Tool:        "bash",
					Command:     "go test ./...",
					Output:      ex,
					Interrupted: rng.Intn(3) == 0,
				}}
				unresolved[fp] = true
			}
			var err error
			st, err = MergeUnbounded(st, d)
			if err != nil {
				t.Fatalf("trial %d step %d: MergeUnbounded: %v", trial, step, err)
			}
		}
		finalized, _, err := FinalizeWithEvictionStats(st)
		if err != nil {
			t.Fatalf("trial %d: FinalizeWithEvictionStats: %v", trial, err)
		}
		got := map[string]bool{}
		for _, f := range finalized.Failures {
			if f.Aggregate {
				for _, m := range f.Members {
					got[m.Fingerprint] = true
				}
			} else {
				got[f.Fingerprint] = true
			}
		}
		for fp := range unresolved {
			if !got[fp] {
				t.Fatalf("trial %d: unresolved failure %q silently dropped!", trial, fp)
			}
		}
		for fp := range got {
			if !unresolved[fp] {
				t.Fatalf("trial %d: resolved failure %q remained!", trial, fp)
			}
		}
	}
}

// TestCounterexampleFixesCheckpoint verifies Invariants 3.1, 3.2, 3.3, 3.4 & Unicode alias rejection.
func TestCounterexampleFixesCheckpoint(t *testing.T) {
	// 3.1: Structural error (duplicate Text.Source across Constraints & Decisions)
	// MUST fail closed without silently wiping Artifacts/Decisions.
	t.Run("DuplicateSourceAcrossConstraintsAndDecisionsFailsClosed", func(t *testing.T) {
		prev := State{
			Version:   Version,
			Artifacts: []Artifact{{Kind: "workspace_path", Path: "a.go", Source: "art:1"}},
			Decisions: []Text{{Source: "dec:keep", Content: "keep me"}},
		}
		_, err := MergeWithEviction(prev, Delta{
			Constraints: []Text{{Source: "dup", Content: "c"}},
			Decisions:   []Text{{Source: "dup", Content: "d"}},
		})
		if err == nil {
			t.Fatal("expected duplicate source error, got nil (eviction masked validation error!)")
		}
	})

	// 3.2: Resolving a failure in an aggregate containing a MaxTextBytes fingerprint
	// must NOT produce an oversized agg.Source that bricks Encode.
	t.Run("ResolveLongFingerprintAggregateRemainsEncodable", func(t *testing.T) {
		longFP := strings.Repeat("x", MaxTextBytes-10)
		ex1, _ := Observe("err1", 64)
		ex2, _ := Observe("err2", 64)
		agg := Failure{
			Fingerprint:        AggregateFailureFingerprint,
			Source:             "checkpoint:aggregate:short",
			Tool:               "bash",
			Output:             ex2,
			Seq:                2,
			Aggregate:          true,
			ExcerptFingerprint: "short",
			Count:              2,
			ConfirmedCount:     2,
			Members: []FailureMember{
				{Fingerprint: longFP, Seq: 1, Tool: "bash", Preview: "err1"},
				{Fingerprint: "short", Seq: 2, Tool: "bash", Preview: "err2"},
			},
		}
		st := State{Version: Version, Failures: []Failure{agg}}
		_ = ex1
		next, err := MergeWithEviction(st, Delta{ResolvedFailures: []string{"short"}})
		if err != nil {
			t.Fatalf("resolving short member bricked checkpoint: %v", err)
		}
		if _, err := Encode(next); err != nil {
			t.Fatalf("re-encoding after resolution failed: %v", err)
		}
	})

	// 3.3: Delta.Failures cannot inject an Aggregate:true failure to overwrite existing members.
	t.Run("DeltaCannotInjectAggregateFailure", func(t *testing.T) {
		ex, _ := Observe("e", 64)
		_, err := MergeUnbounded(State{Version: Version}, Delta{
			Failures: []Failure{{
				Fingerprint:    AggregateFailureFingerprint,
				Source:         "s",
				Tool:           "bash",
				Output:         ex,
				Aggregate:      true,
				Count:          1,
				ConfirmedCount: 1,
				Members:        []FailureMember{{Fingerprint: "m1"}},
			}},
		})
		if err == nil {
			t.Fatal("expected Delta with Aggregate:true failure to be rejected")
		}
	})

	// 3.4: Signed int/int64 overflow safety on Count, Seq, and EvictionStats.Total().
	t.Run("CountSeqAndEvictionStatsOverflowSafe", func(t *testing.T) {
		ex, _ := Observe("e", 64)
		prev := State{
			Version: Version,
			Failures: []Failure{{
				Fingerprint: "fp1", Source: "s1", Tool: "bash", Output: ex,
				Count: math.MaxInt, Seq: math.MaxInt64,
			}},
		}
		next, err := MergeUnbounded(prev, Delta{
			Failures: []Failure{{Fingerprint: "fp1", Source: "s2", Tool: "bash", Output: ex}},
		})
		if err != nil {
			t.Fatalf("MergeUnbounded overflow failed: %v", err)
		}
		if next.Failures[0].Count <= 0 || next.Failures[0].Seq <= 0 {
			t.Fatalf("negative wraparound: count=%d seq=%d", next.Failures[0].Count, next.Failures[0].Seq)
		}
		bigStats := EvictionStats{Constraints: math.MaxInt, Artifacts: math.MaxInt}
		if bigStats.Total() <= 0 {
			t.Fatalf("EvictionStats.Total() wrapped negative: %d", bigStats.Total())
		}
	})

	// Unicode aliases & unpaired UTF-16 surrogates rejected by Decode.
	t.Run("RejectUnicodeAliasesAndSurrogates", func(t *testing.T) {
		badPayloads := []string{
			`{"version":1,"Version":1}`,
			`{"version":1,"\u0076ersion":1}`,
			`{"version":1,"decisions":[{"source":"s","content":"\ud800"}]}`,
			`{"version":1,"decisions":[{"source":"s","content":"\udc00"}]}`,
			`{"version":1,"unknown_field":true}`,
		}
		for _, raw := range badPayloads {
			if _, err := Decode([]byte(raw)); err == nil {
				t.Fatalf("Decode accepted invalid payload: %s", raw)
			}
			_ = json.Valid([]byte(raw))
		}
	})
}
