package hooks

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestRunnerAllowBlockAndMatcher(t *testing.T) {
	dir := t.TempDir()
	r, err := NewRunner(dir, Config{
		EventPreToolUse: {
			{Matcher: "^bash$", Command: `echo "blocked bash" >&2; exit 2`},
			{Matcher: "^read$", Command: `cat`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Matching bash rule blocks with stderr message.
	_, err = r.Run(context.Background(), Payload{
		Event: EventPreToolUse,
		Tool:  "bash",
		Args:  json.RawMessage(`{"command":"rm -rf /"}`),
	})
	if err == nil || !strings.Contains(err.Error(), "blocked bash") {
		t.Fatalf("expected bash hook block, got %v", err)
	}
	// Matching read rule passes and echoes JSON payload from stdin.
	out, err := r.Run(context.Background(), Payload{
		Event: EventPreToolUse,
		Tool:  "read",
		Args:  json.RawMessage(`{"path":"a.go"}`),
	})
	if err != nil {
		t.Fatalf("read hook failed: %v", err)
	}
	if !strings.Contains(out, `"tool":"read"`) {
		t.Fatalf("expected JSON payload on stdin, got %q", out)
	}
	// Non-matching tool is untouched.
	out, err = r.Run(context.Background(), Payload{
		Event: EventPreToolUse,
		Tool:  "glob",
	})
	if err != nil || out != "" {
		t.Fatalf("glob hook = %q, %v", out, err)
	}
}

func TestRunnerInvalidMatcher(t *testing.T) {
	_, err := NewRunner(t.TempDir(), Config{
		EventPreToolUse: {{Matcher: "[invalid", Command: "true"}},
	})
	if err == nil {
		t.Fatal("expected invalid regex error")
	}
}
