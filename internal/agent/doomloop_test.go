package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

func TestCanonicalToolKeyIgnoresArgOrder(t *testing.T) {
	a := CanonicalToolKey("read", `{"path":"a.txt","offset":1}`)
	b := CanonicalToolKey("read", `{"offset":1,"path":"a.txt"}`)
	if a != b {
		t.Fatalf("keys differ for reordered args: %q vs %q", a, b)
	}
	if CanonicalToolKey("read", `{"path":"b.txt"}`) == a {
		t.Fatal("different file must give a different key")
	}
	if CanonicalToolKey("edit", `{"path":"a.txt","offset":1}`) == a {
		t.Fatal("different tool must give a different key")
	}
}

func TestDoomLoopGuardThresholdAndSessionAllow(t *testing.T) {
	g := NewDoomLoopGuard(0)
	for i := 1; i < RepeatedToolCallThreshold; i++ {
		if detected, _ := g.Check("read", `{"path":"a.txt"}`); detected {
			t.Fatalf("call %d tripped the guard, want below threshold", i)
		}
	}
	detected, det := g.Check("read", `{"path":"a.txt"}`)
	if !detected || det == nil || det.RepeatCount != RepeatedToolCallThreshold {
		t.Fatalf("5th call: detected=%v det=%+v", detected, det)
	}
	// A different call breaks the streak.
	if detected, _ := g.Check("read", `{"path":"b.txt"}`); detected {
		t.Fatal("different args must break the streak")
	}
	// Session allow: the same call never trips again.
	for i := 0; i < RepeatedToolCallThreshold; i++ {
		g.Check("read", `{"path":"a.txt"}`)
	}
	g.AllowSession(CanonicalToolKey("read", `{"path":"a.txt"}`))
	for i := 0; i < RepeatedToolCallThreshold*2; i++ {
		if detected, _ := g.Check("read", `{"path":"a.txt"}`); detected {
			t.Fatalf("session-allowed call %d tripped the guard", i)
		}
	}
}

func TestDoomLoopGuardObserveClearsOnChangedOutput(t *testing.T) {
	g := NewDoomLoopGuard(0)
	key := CanonicalToolKey("read", `{"path":"a.txt"}`)
	for i := 0; i < 3; i++ {
		g.Check("read", `{"path":"a.txt"}`)
		g.Observe(key, "same output")
	}
	// The output changed: the call is making progress, streak clears.
	g.Observe(key, "different output")
	if detected, _ := g.Check("read", `{"path":"a.txt"}`); detected {
		t.Fatal("changed output must clear the streak")
	}
	// Identical output keeps the streak: 3 more identical calls trip.
	for i := 0; i < 3; i++ {
		g.Check("read", `{"path":"a.txt"}`)
		g.Observe(key, "same output")
	}
	if detected, _ := g.Check("read", `{"path":"a.txt"}`); !detected {
		t.Fatal("identical outputs must keep the streak to the threshold")
	}
}

func TestDoomLoopGuardRenewsExhaustedAllowance(t *testing.T) {
	g := NewDoomLoopGuard(2)
	const args = `{"path":"renewed.txt"}`
	key := CanonicalToolKey("read", args)
	g.AllowSession(key)
	for range SessionAllowedRepeatCap {
		g.Check("read", args)
	}
	g.AllowSession(key)
	for i := range SessionAllowedKeyLimit - 1 {
		g.AllowSession(CanonicalToolKey("read", fmt.Sprintf(`{"path":"other-%d.txt"}`, i)))
	}
	for range 2 {
		if detected, _ := g.Check("read", args); detected {
			t.Fatal("expired queue slot removed a live renewal")
		}
	}
}

func TestDoomLoopGuardAllowOnceRestartsStreak(t *testing.T) {
	g := NewDoomLoopGuard(0)
	key := CanonicalToolKey("read", `{"path":"a.txt"}`)
	for i := 0; i < RepeatedToolCallThreshold; i++ {
		g.Check("read", `{"path":"a.txt"}`)
	}
	g.AllowOnce(key)
	// One more repeat is count 2, not a trip; four more are needed.
	for i := 0; i < RepeatedToolCallThreshold-2; i++ {
		if detected, _ := g.Check("read", `{"path":"a.txt"}`); detected {
			t.Fatalf("call %d after allow-once tripped early", i)
		}
	}
	if detected, _ := g.Check("read", `{"path":"a.txt"}`); !detected {
		t.Fatal("threshold-1 further repeats after allow-once must trip again")
	}
}

// The loop ends the turn when the user denies a repeated call: the
// 5th identical call never executes, and the terminal reason is
// structured, not an error string to parse.
func TestRunDoomLoopDenyEndsTurn(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		atomic.AddInt32(&calls, 1)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var prompts int32
	cfg := &Config{
		Client:   &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:     &tools.Executor{Root: root},
		Tools:    ToolDefs(),
		System:   "test system",
		Mode:     "auto",
		MaxSteps: 10,
		ConfirmContinuation: func(req ContinuationRequest) (ContinuationDecision, error) {
			atomic.AddInt32(&prompts, 1)
			if req.ToolName != "read" || req.RepeatCount != RepeatedToolCallThreshold {
				t.Errorf("continuation request = %+v", req)
			}
			return ContinuationDecision{Outcome: ContinuationDeny}, nil
		},
	}
	_, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
	if !errors.Is(err, ErrRepeatedToolCallDenied) {
		t.Fatalf("Run error = %v, want ErrRepeatedToolCallDenied", err)
	}
	if cfg.LastTerminalReason != TerminalRepeatedToolCallDenied {
		t.Fatalf("terminal reason = %q, want repeated_tool_call_denied", cfg.LastTerminalReason)
	}
	if got := atomic.LoadInt32(&prompts); got != 1 {
		t.Fatalf("continuation prompts = %d, want 1", got)
	}
	// 5 LLM calls: the 5th returns the repeated call, which is
	// denied before execution — so only 4 tool executions happened,
	// and the 5th call's history entry is the denial observation.
	if got := atomic.LoadInt32(&calls); got != 5 {
		t.Fatalf("LLM calls = %d, want 5", got)
	}
}

func TestRunDoomLoopHeadlessDeniesWithoutPrompt(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &Config{
		Client:   &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:     &tools.Executor{Root: root},
		Tools:    ToolDefs(),
		System:   "test system",
		Mode:     "auto",
		MaxSteps: 10,
		// No ConfirmContinuation: headless must deny, never assume.
	}
	_, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
	if !errors.Is(err, ErrRepeatedToolCallDenied) {
		t.Fatalf("headless Run error = %v, want ErrRepeatedToolCallDenied", err)
	}
}

func TestRunDoomLoopPrintModeWarnsThenDenies(t *testing.T) {
	for _, denyInstead := range []bool{false, true} {
		name := "no-callback"
		if denyInstead {
			name = "deny-instead-of-prompt"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				atomic.AddInt32(&calls, 1)
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
				fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			var events []Event
			cfg := &Config{
				Client:              &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
				Exec:                &tools.Executor{Root: root},
				Tools:               ToolDefs(),
				System:              "test system",
				Mode:                "auto",
				MaxSteps:            10,
				Headless:            true,
				DenyInsteadOfPrompt: denyInstead,
				DoomLoopThreshold:   2,
				OnEvent:             func(ev Event) { events = append(events, ev) },
			}
			if denyInstead {
				cfg.ConfirmContinuation = func(ContinuationRequest) (ContinuationDecision, error) {
					t.Fatal("DenyInsteadOfPrompt must not invoke ConfirmContinuation")
					return ContinuationDecision{}, nil
				}
			}
			_, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
			if !errors.Is(err, ErrRepeatedToolCallDenied) {
				t.Fatalf("Run error = %v, want ErrRepeatedToolCallDenied", err)
			}
			if cfg.LastTerminalReason != TerminalRepeatedToolCallDenied {
				t.Fatalf("terminal reason = %q, want %q", cfg.LastTerminalReason, TerminalRepeatedToolCallDenied)
			}
			if !strings.Contains(err.Error(), "repeated 2 times") {
				t.Fatalf("denial error = %q, want configured threshold 2", err.Error())
			}
			// Threshold 2: call 1 runs; call 2 trips (1st trip warns & clears streak);
			// call 3 runs; call 4 trips (2nd trip denies and ends the turn).
			if got := atomic.LoadInt32(&calls); got != 4 {
				t.Fatalf("LLM calls = %d, want 4 (warn on 2nd, deny on 4th)", got)
			}
			var doomEnds int
			for _, ev := range events {
				if ev.Kind == EventToolEnd && errors.Is(ev.ToolErr, ErrRepeatedToolCallDenied) {
					doomEnds++
					if !strings.Contains(ev.ToolOutput, "requested 2 times") {
						t.Fatalf("tool warning = %q, want configured threshold 2", ev.ToolOutput)
					}
				}
			}
			if doomEnds != 2 {
				t.Fatalf("doom-loop tool denials = %d, want 2 (1 warning + 1 terminal)", doomEnds)
			}
		})
	}
}

func TestRunDoomLoopDenyInsteadOfPromptEndsImmediately(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		atomic.AddInt32(&calls, 1)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &Config{
		Client:              &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:                &tools.Executor{Root: root},
		Tools:               ToolDefs(),
		System:              "test system",
		Mode:                "auto",
		MaxSteps:            10,
		DenyInsteadOfPrompt: true,
		DoomLoopThreshold:   3,
		ConfirmContinuation: func(ContinuationRequest) (ContinuationDecision, error) {
			t.Fatal("DenyInsteadOfPrompt must not invoke ConfirmContinuation")
			return ContinuationDecision{}, nil
		},
	}
	_, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
	if !errors.Is(err, ErrRepeatedToolCallDenied) {
		t.Fatalf("Run error = %v, want ErrRepeatedToolCallDenied", err)
	}
	if !strings.Contains(err.Error(), "repeated 3 times") {
		t.Fatalf("denial error = %q, want configured threshold 3", err.Error())
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("LLM calls = %d, want 3 (immediate denial on first trip)", got)
	}
}

func TestRunDoomLoopContinuationTimeoutPreservesTimeout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := session.New("cont-timeout")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := &Config{
		Client:            &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:              &tools.Executor{Root: root},
		Tools:             ToolDefs(),
		Session:           store,
		System:            "test system",
		Mode:              "auto",
		MaxSteps:          10,
		DoomLoopThreshold: 2,
		ConfirmContinuation: func(ContinuationRequest) (ContinuationDecision, error) {
			return ContinuationDecision{Outcome: ContinuationDeny}, fmt.Errorf("%w: continuation request cont-1 after 1s", ErrApprovalTimedOut)
		},
	}
	_, _, err = cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
	if !errors.Is(err, ErrApprovalTimedOut) {
		t.Fatalf("Run error = %v, want ErrApprovalTimedOut", err)
	}
	if errors.Is(err, ErrRepeatedToolCallDenied) {
		t.Fatalf("continuation timeout reported as user denial: %v", err)
	}
	if cfg.LastTerminalReason != TerminalContinuationTimedOut {
		t.Fatalf("terminal reason = %q, want %q", cfg.LastTerminalReason, TerminalContinuationTimedOut)
	}
	if cfg.LastTaskOutcome != OutcomeIncomplete {
		t.Fatalf("task outcome = %q, want %q", cfg.LastTaskOutcome, OutcomeIncomplete)
	}
	auditBytes, err := os.ReadFile(store.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	entry := decodeSingleAuditEntry(t, auditBytes)
	if entry.Kind != tools.AuditKindContinuation || entry.Decision != tools.AuditDispositionTimedOut || entry.Disposition != tools.AuditDispositionTimedOut || entry.OutcomeSource != tools.AuditSourceTimeout {
		t.Fatalf("unexpected continuation timeout audit classification: %+v", entry)
	}
	if entry.Approver != tools.AuditSourceTimeout || entry.Reason != "continuation prompt timed out" || !strings.Contains(entry.Error, "approval timed out: continuation request cont-1") {
		t.Fatalf("audit missing timeout details: %+v", entry)
	}
	if entry.ToolCallID != "call_1" || entry.InvocationID == "" {
		t.Fatalf("audit missing correlation IDs: %+v", entry)
	}
	if got := entry.Classify(); got.Kind != tools.AuditKindContinuation || got.Disposition != tools.AuditDispositionTimedOut || got.OutcomeSource != tools.AuditSourceTimeout || got.ToolCallID != "call_1" || got.InvocationID != entry.InvocationID {
		t.Fatalf("Classify() = %+v", got)
	}
	if strings.Contains(string(auditBytes), "repeated tool call denied") {
		t.Fatalf("audit wrongly recorded user denial: %s", auditBytes)
	}
}

func decodeSingleAuditEntry(t *testing.T, data []byte) tools.AuditEntry {
	t.Helper()
	var matched []tools.AuditEntry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry tools.AuditEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode audit line %q: %v", line, err)
		}
		if entry.Kind == tools.AuditKindApproval || entry.Kind == tools.AuditKindContinuation || entry.Kind == tools.AuditKindDenied {
			matched = append(matched, entry)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("got %d decision audit entries (%+v), want 1; raw=%s", len(matched), matched, data)
	}
	return matched[0]
}

func TestRunDoomLoopContinuationDenyAuditClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ask        bool
		wantSource string
	}{
		{name: "explicit user denial", ask: true, wantSource: tools.AuditSourceUser},
		{name: "policy denial without prompt", ask: false, wantSource: tools.AuditSourcePolicy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			store, err := session.New("cont-deny")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_deny\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
				fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			cfg := &Config{
				Client:            &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
				Exec:              &tools.Executor{Root: root},
				Tools:             ToolDefs(),
				Session:           store,
				System:            "test system",
				Mode:              "auto",
				MaxSteps:          10,
				DoomLoopThreshold: 2,
			}
			if tc.ask {
				cfg.ConfirmContinuation = func(ContinuationRequest) (ContinuationDecision, error) {
					return ContinuationDecision{Outcome: ContinuationDeny}, nil
				}
			}
			_, _, err = cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
			if !errors.Is(err, ErrRepeatedToolCallDenied) {
				t.Fatalf("Run error = %v, want ErrRepeatedToolCallDenied", err)
			}
			auditBytes, err := os.ReadFile(store.AuditPath())
			if err != nil {
				t.Fatal(err)
			}
			entry := decodeSingleAuditEntry(t, auditBytes)
			if entry.Kind != tools.AuditKindContinuation || entry.Decision != tools.AuditDispositionDenied || entry.Disposition != tools.AuditDispositionDenied || entry.OutcomeSource != tc.wantSource || entry.Approver != tc.wantSource {
				t.Fatalf("unexpected continuation denial audit entry: %+v", entry)
			}
			if entry.Error != "repeated tool call denied" || entry.ToolCallID != "call_deny" || entry.InvocationID == "" {
				t.Fatalf("audit missing error or correlation IDs: %+v", entry)
			}
			if got := entry.Classify(); got.Kind != tools.AuditKindContinuation || got.Disposition != tools.AuditDispositionDenied || got.OutcomeSource != tc.wantSource || got.ToolCallID != "call_deny" || got.InvocationID != entry.InvocationID {
				t.Fatalf("Classify() = %+v", got)
			}
		})
	}
}

func TestRunDoomLoopContinuationTimeoutPreservesTimeoutDuringPendingJobDrain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_bg\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"sleep 5\\\",\\\"background\\\":true}\"}}]}}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_read\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
		}
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	exec := &tools.Executor{Root: root, BackgroundThreshold: tools.DefaultBackgroundThreshold}
	defer func() { _ = exec.CloseJobs(context.Background()) }()

	maxDur := int64(1)
	cfg := &Config{
		Client:            &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:              exec,
		Tools:             ToolDefs(),
		System:            "test system",
		Mode:              "auto",
		MaxSteps:          10,
		DoomLoopThreshold: 2,
		DrainTimeout:      5 * time.Second,
		TurnBudget:        &turnbudget.Policy{MaxDurationSeconds: &maxDur},
		ConfirmContinuation: func(ContinuationRequest) (ContinuationDecision, error) {
			time.Sleep(20 * time.Millisecond)
			return ContinuationDecision{Outcome: ContinuationDeny}, fmt.Errorf("%w: continuation request cont-1 after 20ms", ErrApprovalTimedOut)
		},
	}
	_, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "start job then read"}})
	if !errors.Is(err, ErrApprovalTimedOut) {
		t.Fatalf("Run error = %v, want ErrApprovalTimedOut", err)
	}
	if cfg.LastTerminalReason != TerminalContinuationTimedOut {
		t.Fatalf("terminal reason = %q, want %q", cfg.LastTerminalReason, TerminalContinuationTimedOut)
	}
	if cfg.LastTaskOutcome != OutcomeIncomplete {
		t.Fatalf("task outcome = %q, want %q", cfg.LastTaskOutcome, OutcomeIncomplete)
	}
}

func TestRunDoomLoopContinuationTimeoutPreservesTimeoutDuringToolEndCallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_read\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"a.txt\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	maxDur := int64(1)
	cfg := &Config{
		Client:            &llm.Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:              &tools.Executor{Root: root},
		Tools:             ToolDefs(),
		System:            "test system",
		Mode:              "auto",
		MaxSteps:          10,
		DoomLoopThreshold: 2,
		TurnBudget:        &turnbudget.Policy{MaxDurationSeconds: &maxDur},
		ConfirmContinuation: func(ContinuationRequest) (ContinuationDecision, error) {
			return ContinuationDecision{Outcome: ContinuationDeny}, fmt.Errorf("%w: continuation request cont-1 after 20ms", ErrApprovalTimedOut)
		},
	}
	cfg.OnEvent = func(ev Event) {
		if ev.Kind == EventToolEnd && errors.Is(ev.ToolErr, ErrApprovalTimedOut) {
			if deadline, ok := cfg.resources.tracker.Deadline(); ok {
				time.Sleep(time.Until(deadline) + 20*time.Millisecond)
			}
		}
	}
	_, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "read a.txt"}})
	if !errors.Is(err, ErrApprovalTimedOut) {
		t.Fatalf("Run error = %v, want ErrApprovalTimedOut", err)
	}
	if cfg.LastTerminalReason != TerminalContinuationTimedOut {
		t.Fatalf("terminal reason = %q, want %q", cfg.LastTerminalReason, TerminalContinuationTimedOut)
	}
	if cfg.LastTaskOutcome != OutcomeIncomplete {
		t.Fatalf("task outcome = %q, want %q", cfg.LastTaskOutcome, OutcomeIncomplete)
	}
}
