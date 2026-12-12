package session

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"velorax/internal/llm"
)

// TestPropertyRollbackInvariants verifies all algebraic invariants of Rollback:
// 1. Result is always an exact prefix of input.
// 2. Rollback(msgs, 0) is a no-op.
// 3. Dropped turns is bounded by [0, min(n, totalTurns)].
// 4. Rolling back >= totalTurns leaves zero turn-starts.
func TestPropertyRollbackInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(1337))
	roles := []string{"user", "assistant", "tool"}

	for trial := 0; trial < 200; trial++ {
		nMsgs := rng.Intn(30)
		msgs := make([]llm.Message, nMsgs)
		totalTurns := 0
		for i := 0; i < nMsgs; i++ {
			role := roles[rng.Intn(len(roles))]
			msgs[i] = llm.Message{
				Role:    role,
				Content: fmt.Sprintf("msg-%d-%d", trial, i),
			}
			if IsTurnStart(msgs[i]) {
				totalTurns++
			}
		}

		// Invariant: n=0 is a no-op.
		out0, drop0 := Rollback(msgs, 0)
		if drop0 != 0 || !reflect.DeepEqual(out0, msgs) {
			t.Fatalf("trial %d: Rollback(msgs, 0) was not a no-op: drop=%d", trial, drop0)
		}

		// Random n in [1, totalTurns+3].
		n := 1 + rng.Intn(totalTurns+3)
		out, dropped := Rollback(msgs, n)

		// Invariant: prefix property.
		if len(out) > len(msgs) {
			t.Fatalf("trial %d: len(out)=%d > len(msgs)=%d", trial, len(out), len(msgs))
		}
		if !reflect.DeepEqual(out, msgs[:len(out)]) {
			t.Fatalf("trial %d: out is not a prefix of msgs", trial)
		}

		// Invariant: dropped equals exact number of removed messages.
		if dropped != len(msgs)-len(out) {
			t.Fatalf("trial %d: dropped=%d != len(msgs)(%d) - len(out)(%d)", trial, dropped, len(msgs), len(out))
		}

		// Invariant: remaining turn starts == max(0, totalTurns - n).
		remTurns := 0
		for _, m := range out {
			if IsTurnStart(m) {
				remTurns++
			}
		}
		wantRemTurns := totalTurns - n
		if wantRemTurns < 0 {
			wantRemTurns = 0
		}
		if remTurns != wantRemTurns {
			t.Fatalf("trial %d: remaining turns=%d != want %d (totalTurns=%d, n=%d)", trial, remTurns, wantRemTurns, totalTurns, n)
		}

		// Invariant: rolling back >= totalTurns leaves 0 turn starts.
		if n >= totalTurns && remTurns != 0 {
			t.Fatalf("trial %d: n=%d >= totalTurns=%d but %d turn starts remain", trial, n, totalTurns, remTurns)
		}
	}
}

// TestPropertySessionAppendRewriteRoundTrip verifies that arbitrary sequences
// of Append and Rewrite operations always round-trip through Load identically.
func TestPropertySessionAppendRewriteRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rng := rand.New(rand.NewSource(2026))

	for trial := 0; trial < 15; trial++ {
		id := fmt.Sprintf("prop-session-%d", trial)
		s, err := Open(id, OpenOptions{})
		if err != nil {
			t.Fatalf("trial %d Open: %v", trial, err)
		}

		var want []llm.Message
		nOps := 1 + rng.Intn(12)
		for op := 0; op < nOps; op++ {
			m := llm.Message{
				Role:    []string{"user", "assistant"}[op%2],
				Content: fmt.Sprintf("trial-%d-op-%d-val-%d", trial, op, rng.Intn(10000)),
			}
			if err := s.Append(m); err != nil {
				_ = s.Close()
				t.Fatalf("trial %d Append %d: %v", trial, op, err)
			}
			want = append(want, m)
		}

		got, err := Load(id)
		if err != nil {
			_ = s.Close()
			t.Fatalf("trial %d Load: %v", trial, err)
		}
		if !reflect.DeepEqual(want, got) {
			_ = s.Close()
			t.Fatalf("trial %d Append/Load mismatch:\nwant=%#v\ngot=%#v", trial, want, got)
		}

		// Rewrite to a random prefix and verify round-trip.
		cut := rng.Intn(len(want) + 1)
		prefix := want[:cut]
		if err := s.Rewrite(prefix); err != nil {
			_ = s.Close()
			t.Fatalf("trial %d Rewrite: %v", trial, err)
		}
		gotAfter, err := Load(id)
		if err != nil {
			_ = s.Close()
			t.Fatalf("trial %d Load after Rewrite: %v", trial, err)
		}
		if len(prefix) == 0 && len(gotAfter) == 0 {
			// nil vs empty slice both mean empty transcript.
		} else if !reflect.DeepEqual(prefix, gotAfter) {
			_ = s.Close()
			t.Fatalf("trial %d Rewrite/Load mismatch:\nwant=%#v\ngot=%#v", trial, prefix, gotAfter)
		}

		if err := s.Close(); err != nil {
			t.Fatalf("trial %d Close: %v", trial, err)
		}
	}
}
