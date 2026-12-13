package hooks

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestPropertyHooksInvariants verifies key safety and isolation invariants:
// 1. PreToolUse fail-fast: a blocking rule prevents subsequent rules from running.
// 2. Non-matching tools never trigger rules and tolerate invalid raw args.
// 3. Output from noisy hooks is strictly bounded by maxHookOutputBytes.
// 4. Cancelled contexts abort hooks promptly without hanging.
func TestPropertyHooksInvariants(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook invariant test")
	}

	t.Run("FailFastStopsSubsequentRules", func(t *testing.T) {
		dir := t.TempDir()
		marker := filepath.Join(dir, "should-not-exist")
		r, err := NewRunner(dir, Config{
			EventPreToolUse: {
				{Matcher: "^write$", Command: `echo "deny" >&2; exit 1`},
				{Matcher: "^write$", Command: `touch "` + marker + `"`},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Run(context.Background(), Payload{
			Event: EventPreToolUse,
			Tool:  "write",
			Args:  json.RawMessage(`{invalid-json`),
		})
		if err == nil || !strings.Contains(err.Error(), "deny") {
			t.Fatalf("expected deny error, got %v", err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("INVARIANT VIOLATION: second rule executed after first rule blocked")
		}
	})

	t.Run("OutputStrictlyBounded", func(t *testing.T) {
		dir := t.TempDir()
		r, err := NewRunner(dir, Config{
			EventPostToolUse: {
				{Matcher: "^bash$", Command: `head -c 200000 /dev/zero | tr '\0' 'A'`},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Run(context.Background(), Payload{
			Event: EventPostToolUse,
			Tool:  "bash",
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(out) > maxHookOutputBytes {
			t.Fatalf("INVARIANT VIOLATION: output length %d exceeded cap %d", len(out), maxHookOutputBytes)
		}
		if len(out) != maxHookOutputBytes {
			t.Fatalf("expected capped output length %d, got %d", maxHookOutputBytes, len(out))
		}
	})

	t.Run("CancelledContextAbortsPromptly", func(t *testing.T) {
		dir := t.TempDir()
		r, err := NewRunner(dir, Config{
			EventPreToolUse: {
				// Use a compound command so shells cannot exec-replace sleep,
				// ensuring forked child processes are killed with the process group.
				{Matcher: "^bash$", Command: `sleep 10; echo never`, TimeoutSeconds: 10},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err = r.Run(ctx, Payload{Event: EventPreToolUse, Tool: "bash"})
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if elapsed > 2*time.Second {
			t.Fatalf("hook cancellation took too long: %v", elapsed)
		}
	})

	t.Run("NonMatchingZeroAlloc", func(t *testing.T) {
		dir := t.TempDir()
		r, err := NewRunner(dir, Config{
			EventPostToolUse: {
				{Matcher: "^write$", Command: `exit 1`},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		p := Payload{
			Event:  EventPostToolUse,
			Tool:   "read",
			Output: strings.Repeat("x", 32*1024),
		}
		allocs := testing.AllocsPerRun(50, func() {
			out, runErr := r.Run(context.Background(), p)
			if runErr != nil || out != "" {
				t.Fatalf("unexpected non-matching hook result: %q, %v", out, runErr)
			}
		})
		if allocs != 0 {
			t.Fatalf("expected 0 allocs on non-matching tool, got %.1f", allocs)
		}
	})
}
