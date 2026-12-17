package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"nook/internal/llm"
	"nook/internal/tools"
)

// Step-cap grace period: with MaxSteps 2 the model calls the same
// read twice, hits the cap, and gets one final wrap-up grace call (keeping
// tools immutable on the wire for KV cache stability). The
// turn still returns the cap error with TerminalMaxTurns, but its
// final text is the grace answer, not the last tool step's text.
func TestRunStepCapGracePeriod(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		n := atomic.AddInt32(&calls, 1)
		if n <= 2 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		// The grace call: no tools were offered, so the model must
		// answer in text.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"best effort summary\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var events []Event
	cfg := &Config{
		Client:   &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:     &tools.Executor{Root: root},
		Tools:    ToolDefs(),
		System:   "test system",
		Mode:     "auto",
		MaxSteps: 2,
		OnEvent:  func(e Event) { events = append(events, e) },
	}
	text, total, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
	if err == nil || !strings.Contains(err.Error(), "step cap reached") {
		t.Fatalf("Run error = %v, want the step-cap error", err)
	}
	if cfg.LastTerminalReason != TerminalMaxTurns {
		t.Fatalf("terminal reason = %q, want max_turns", cfg.LastTerminalReason)
	}
	if text != "best effort summary" {
		t.Fatalf("final text = %q, want the grace answer", text)
	}
	// The terminal error event must carry the grace text too: the
	// RPC server only sees the event stream, and without it the
	// GUI's agent_settled.text comes out empty on every capped turn.
	var errEvent *Event
	for i := range events {
		if events[i].Kind == EventError {
			errEvent = &events[i]
		}
	}
	if errEvent == nil {
		t.Fatal("no EventError emitted for the capped turn")
	}
	if errEvent.Text != "best effort summary" {
		t.Fatalf("error event text = %q, want the grace answer", errEvent.Text)
	}
	if errEvent.TerminalReason != TerminalMaxTurns {
		t.Fatalf("error event reason = %q, want max_turns", errEvent.TerminalReason)
	}
	if total.TotalTokens != 15+15+23 {
		t.Fatalf("total tokens = %d, want 53 (two steps + grace)", total.TotalTokens)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("LLM calls = %d, want 3 (two steps + one grace call)", got)
	}
}

// Blocked-grace summary: a turn that would settle `blocked` with an
// empty text now gets one tool-less final call, and its summary
// becomes the settled text. The model reads a missing file three
// times (three consecutive all-failed steps), then the grace call
// answers in text. The grace request must carry the blocked reason
// and the last error, so the summary names what actually failed.
func TestRunBlockedGracePeriod(t *testing.T) {
	root := t.TempDir()
	var calls int32
	var graceBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		n := atomic.AddInt32(&calls, 1)
		if n == 4 {
			body, _ := io.ReadAll(r.Body)
			graceBody = string(body)
		}
		if n <= 3 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"missing.txt\\\"}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		// The grace call: no tools were offered, so the model must
		// answer in text.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"blocked summary: the file was never found\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var events []Event
	cfg := &Config{
		Client:  &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:    &tools.Executor{Root: root},
		Tools:   ToolDefs(),
		System:  "test system",
		Mode:    "auto",
		OnEvent: func(e Event) { events = append(events, e) },
	}
	text, total, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read missing.txt"}})
	if err == nil || !strings.Contains(err.Error(), "task blocked") {
		t.Fatalf("Run error = %v, want the blocked error", err)
	}
	if cfg.LastTerminalReason != TerminalBlocked {
		t.Fatalf("terminal reason = %q, want blocked", cfg.LastTerminalReason)
	}
	if text != "blocked summary: the file was never found" {
		t.Fatalf("final text = %q, want the grace answer", text)
	}
	var errEvent *Event
	for i := range events {
		if events[i].Kind == EventError {
			errEvent = &events[i]
		}
	}
	if errEvent == nil {
		t.Fatal("no EventError emitted for the blocked turn")
	}
	if errEvent.Text != "blocked summary: the file was never found" {
		t.Fatalf("error event text = %q, want the grace answer", errEvent.Text)
	}
	if errEvent.TerminalReason != TerminalBlocked {
		t.Fatalf("error event reason = %q, want blocked", errEvent.TerminalReason)
	}
	if total.TotalTokens != 15+15+15+23 {
		t.Fatalf("total tokens = %d, want 68 (three steps + grace)", total.TotalTokens)
	}
	if got := atomic.LoadInt32(&calls); got != 4 {
		t.Fatalf("LLM calls = %d, want 4 (three steps + one grace call)", got)
	}
	// The grace call's prompt names the block and the failed file.
	if !strings.Contains(graceBody, "blocked") || !strings.Contains(graceBody, "missing.txt") {
		t.Fatalf("grace request body lacks the blocked reason or the last error:\n%s", graceBody)
	}
}

func TestGraceCallKeepsPrefixImmutableAndNeverExecutesTools(t *testing.T) {
	t.Run("normal_run_preserves_hashes_and_appends", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			n := atomic.AddInt32(&calls, 1)
			if n == 1 {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
				fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"grace wrap-up\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		var traces []llm.RequestTrace
		cfg := &Config{
			Client:        &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
			Exec:          &tools.Executor{Root: root},
			Tools:         ToolDefs(),
			System:        "immutable system prompt",
			Mode:          "auto",
			MaxSteps:      1,
			TraceRequests: true,
			OnEvent: func(e Event) {
				if e.Request != nil {
					traces = append(traces, *e.Request)
				}
			},
		}
		text, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
		if err == nil || cfg.LastTerminalReason != TerminalMaxTurns || text != "grace wrap-up" {
			t.Fatalf("Run = (%q, reason=%q, err=%v)", text, cfg.LastTerminalReason, err)
		}
		if len(traces) != 2 {
			t.Fatalf("got %d traces, want 2: %+v", len(traces), traces)
		}
		if traces[1].SystemHash != traces[0].SystemHash || traces[1].SystemChanged {
			t.Fatalf("grace call changed SystemHash: step1=%q grace=%q", traces[0].SystemHash, traces[1].SystemHash)
		}
		if traces[1].ToolsHash != traces[0].ToolsHash || traces[1].ToolsChanged {
			t.Fatalf("grace call changed ToolsHash: step1=%q grace=%q", traces[0].ToolsHash, traces[1].ToolsHash)
		}
		if traces[1].Relation != "append" || traces[1].SharedMessages != len(traces[0].MessageHashes) {
			t.Fatalf("grace call did not append to prior prefix: trace0=%+v trace1=%+v", traces[0], traces[1])
		}
	})

	t.Run("worker_run_preserves_hashes_and_appends", func(t *testing.T) {
		c := subtaskConfig(t)
		c.MaxSteps = 2
		c.TraceRequests = true
		if err := os.WriteFile(filepath.Join(c.Exec.Root, "a.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c.Exec.Root, "b.txt"), []byte("world\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		events, bodies, err := runVerification(t, c,
			verificationTool(tools.DelegateTool, map[string]string{"task": "inspect a.txt", "context": ""}),
			verificationTool("read", map[string]string{"path": "a.txt"}),
			verificationTool("read", map[string]string{"path": "b.txt"}),
			textSSE("worker findings"),
			textSSE("parent done"),
		)
		if err != nil || len(bodies) != 5 {
			t.Fatalf("worker run: requests=%d err=%v", len(bodies), err)
		}
		var childTraces []llm.RequestTrace
		for _, e := range events {
			if e.Kind == EventLLMRequest && e.SubtaskID != "" && e.Request != nil {
				childTraces = append(childTraces, *e.Request)
			}
		}
		if len(childTraces) != 3 {
			t.Fatalf("got %d worker traces, want 3: %+v", len(childTraces), childTraces)
		}
		if childTraces[2].SystemHash != childTraces[1].SystemHash || childTraces[2].SystemChanged {
			t.Fatalf("worker grace call changed SystemHash: step2=%q grace=%q", childTraces[1].SystemHash, childTraces[2].SystemHash)
		}
		if childTraces[2].ToolsHash != childTraces[1].ToolsHash || childTraces[2].ToolsChanged {
			t.Fatalf("worker grace call changed ToolsHash: step2=%q grace=%q", childTraces[1].ToolsHash, childTraces[2].ToolsHash)
		}
		if childTraces[2].Relation != "append" || childTraces[2].SharedMessages != len(childTraces[1].MessageHashes) {
			t.Fatalf("worker grace call did not append to prior prefix: trace1=%+v trace2=%+v", childTraces[1], childTraces[2])
		}
		if !strings.Contains(bodies[3], "No tools are available for this final response") {
			t.Fatalf("worker grace closing user message missing worker directive:\n%s", bodies[3])
		}
	})

	t.Run("tool_calls_in_grace_response_never_execute", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var calls int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			n := atomic.AddInt32(&calls, 1)
			if n == 1 {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
				fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			// Model ignores instruction and emits a mutating write tool call (with text) during graceCall.
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"trying to write\",\"tool_calls\":[{\"index\":0,\"id\":\"call_grace\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"path\\\":\\\"escaped.txt\\\",\\\"content\\\":\\\"bad\\\"}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":5,\"total_tokens\":25}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		cfg := &Config{
			Client:   &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
			Exec:     &tools.Executor{Root: root},
			Tools:    ToolDefs(),
			System:   "test system",
			Mode:     "auto",
			MaxSteps: 1,
		}
		text, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
		if err == nil || cfg.LastTerminalReason != TerminalMaxTurns {
			t.Fatalf("Run = (%q, reason=%q, err=%v), want step cap max_turns", text, cfg.LastTerminalReason, err)
		}
		if text != "" {
			t.Fatalf("grace call returning tool call should not be accepted as final text, got %q", text)
		}
		if _, statErr := os.Stat(filepath.Join(root, "escaped.txt")); !os.IsNotExist(statErr) {
			t.Fatal("grace call executed a tool call and created escaped.txt")
		}
	})
}
