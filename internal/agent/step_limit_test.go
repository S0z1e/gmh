package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"nook/internal/llm"
	"nook/internal/tools"
)

type recordedLLMRequest struct {
	Tools    []json.RawMessage `json:"tools"`
	Messages []llm.Message     `json:"messages"`
}

func startFreshToolStepServer(t *testing.T, root string, toolSteps int, finalText string) (*httptest.Server, *atomic.Int32, *[]recordedLLMRequest, *sync.Mutex) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "work.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var mu sync.Mutex
	var requests []recordedLLMRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req recordedLLMRequest
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		n := int(calls.Add(1))
		isGrace := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "user" &&
			strings.Contains(req.Messages[len(req.Messages)-1].Content, "Do not call any more tools")
		if len(req.Tools) > 0 && !isGrace && n <= toolSteps {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"work.txt\\\",\\\"offset\\\":%d}\"}}]}}]}\n\n", n, n)
			fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", finalText)
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	return srv, &calls, &requests, &mu
}

func TestRunDefaultStepLimitEnforced(t *testing.T) {
	root := t.TempDir()
	// Produce 60 fresh tool calls so only the default 50-step cap stops the turn.
	srv, calls, requests, mu := startFreshToolStepServer(t, root, 60, "grace summary after default cap")
	defer srv.Close()

	var errEvent *Event
	cfg := &Config{
		Client: &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:   &tools.Executor{Root: root},
		Tools:  ToolDefs(),
		System: "test system",
		Mode:   "auto",
		OnEvent: func(e Event) {
			if e.Kind == EventError {
				ev := e
				errEvent = &ev
			}
		},
	}
	if limit, limited := cfg.EffectiveMaxSteps(); !limited || limit != DefaultMaxSteps {
		t.Fatalf("EffectiveMaxSteps() = (%d, %v), want (%d, true)", limit, limited, DefaultMaxSteps)
	}

	text, total, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "keep reading"}})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("step cap reached (%d)", DefaultMaxSteps)) {
		t.Fatalf("Run error = %v, want step cap reached (%d)", err, DefaultMaxSteps)
	}
	if cfg.LastTerminalReason != TerminalMaxTurns || cfg.LastTaskOutcome != OutcomeIncomplete {
		t.Fatalf("reason=%q outcome=%q, want max_turns/incomplete", cfg.LastTerminalReason, cfg.LastTaskOutcome)
	}
	if text != "grace summary after default cap" {
		t.Fatalf("final text = %q, want grace summary", text)
	}
	if errEvent == nil || errEvent.TerminalReason != TerminalMaxTurns || errEvent.TaskOutcome != OutcomeIncomplete || errEvent.Text != text {
		t.Fatalf("errEvent = %+v", errEvent)
	}
	if got := calls.Load(); got != DefaultMaxSteps+1 {
		t.Fatalf("LLM calls = %d, want %d (50 tool steps + 1 grace call)", got, DefaultMaxSteps+1)
	}
	if wantTokens := DefaultMaxSteps*15 + 23; total.TotalTokens != wantTokens {
		t.Fatalf("total tokens = %d, want %d", total.TotalTokens, wantTokens)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*requests) != DefaultMaxSteps+1 {
		t.Fatalf("recorded requests = %d, want %d", len(*requests), DefaultMaxSteps+1)
	}
	if len((*requests)[DefaultMaxSteps].Tools) != len((*requests)[0].Tools) {
		t.Fatalf("grace request exposed %d tools, want %d (immutable tools schema)", len((*requests)[DefaultMaxSteps].Tools), len((*requests)[0].Tools))
	}
}

func TestRunPositiveStepLimitOverridesDefault(t *testing.T) {
	t.Run("above_default", func(t *testing.T) {
		root := t.TempDir()
		srv, calls, _, _ := startFreshToolStepServer(t, root, 55, "finished past 50")
		defer srv.Close()

		cfg := &Config{
			Client:   &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
			Exec:     &tools.Executor{Root: root},
			Tools:    ToolDefs(),
			System:   "test system",
			Mode:     "auto",
			MaxSteps: 56,
		}
		text, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "finish in 55"}})
		if err != nil {
			t.Fatalf("Run error = %v, want nil", err)
		}
		if text != "finished past 50" || cfg.LastTerminalReason != TerminalEndTurn {
			t.Fatalf("text=%q reason=%q, want finished past 50 / end_turn", text, cfg.LastTerminalReason)
		}
		if got := calls.Load(); got != 56 {
			t.Fatalf("LLM calls = %d, want 56", got)
		}
	})

	t.Run("below_default", func(t *testing.T) {
		root := t.TempDir()
		srv, calls, requests, mu := startFreshToolStepServer(t, root, 10, "grace at 3")
		defer srv.Close()

		cfg := &Config{
			Client:   &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
			Exec:     &tools.Executor{Root: root},
			Tools:    ToolDefs(),
			System:   "test system",
			Mode:     "auto",
			MaxSteps: 3,
		}
		text, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "cap at 3"}})
		if err == nil || !strings.Contains(err.Error(), "step cap reached (3)") {
			t.Fatalf("Run error = %v, want step cap reached (3)", err)
		}
		if text != "grace at 3" || cfg.LastTerminalReason != TerminalMaxTurns || cfg.LastTaskOutcome != OutcomeIncomplete {
			t.Fatalf("text=%q reason=%q outcome=%q", text, cfg.LastTerminalReason, cfg.LastTaskOutcome)
		}
		if got := calls.Load(); got != 4 {
			t.Fatalf("LLM calls = %d, want 4 (3 steps + 1 grace)", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len((*requests)[3].Tools) != len((*requests)[0].Tools) {
			t.Fatalf("grace request exposed %d tools, want %d (immutable tools schema)", len((*requests)[3].Tools), len((*requests)[0].Tools))
		}
	})
}
