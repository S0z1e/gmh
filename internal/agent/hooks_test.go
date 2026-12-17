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
	"sync/atomic"
	"testing"

	"nook/internal/llm"
	"nook/internal/tools"
)

// fakePluginRunner stands in for the plugin registry in loop tests:
// it denies, rewrites args, or rewrites results as configured.
type fakePluginRunner struct {
	deny      string            // deny every tool_call with this reason ("" = allow)
	rewrite   map[string]string // tool -> replacement args JSON
	result    map[string]string // tool -> replacement observation
	callCalls int
	// stopBlocks is how many times RunStopHooks vetoes the turn
	// end, with stopReason, before allowing it.
	stopBlocks int
	stopReason string
	stopCalls  int
}

func (h *fakePluginRunner) Has(_ string) bool { return false }

func (h *fakePluginRunner) Call(_ context.Context, _, _ string) (string, error) {
	return "", nil
}

func (h *fakePluginRunner) RunToolCallHooks(_ context.Context, tool, argsJSON string) (string, string) {
	h.callCalls++
	if h.deny != "" {
		return argsJSON, h.deny
	}
	if r, ok := h.rewrite[tool]; ok {
		return r, ""
	}
	return argsJSON, ""
}

func (h *fakePluginRunner) RunToolResultHooks(_ context.Context, tool, _, result string, _ error) string {
	if r, ok := h.result[tool]; ok {
		return r
	}
	return result
}

func (h *fakePluginRunner) RunStopHooks(_ context.Context, _, _ string) string {
	h.stopCalls++
	if h.stopCalls <= h.stopBlocks {
		return h.stopReason
	}
	return ""
}

// toolCallSSE renders one tool-call turn as chat SSE, with the
// arguments split across two fragments (as real streams do).
func toolCallSSE(id, name, args string) string {
	runes := []rune(args)
	half := len(runes) / 2
	quote := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	var sb strings.Builder
	fmt.Fprintf(&sb, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":%s,\"function\":{\"name\":%s,\"arguments\":%s}}]}}]}\n\n", quote(id), quote(name), quote(string(runes[:half])))
	fmt.Fprintf(&sb, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":%s}}]}}]}\n\n", quote(string(runes[half:])))
	sb.WriteString("data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
	sb.WriteString("data: [DONE]\n\n")
	return sb.String()
}

func textSSE(text string) string {
	content, _ := json.Marshal(text)
	return "data: {\"choices\":[{\"delta\":{\"content\":" + string(content) + "}}]}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23}}\n\n" +
		"data: [DONE]\n\n"
}

// runTwoTurns runs a mock two-turn conversation (a tool call, then a
// final text turn) and returns the events and the request body of the
// second turn, which carries the tool observation the model saw.
func runTwoTurns(t *testing.T, cfg *Config, firstTurn string) ([]Event, string) {
	t.Helper()
	var calls int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		if atomic.AddInt32(&calls, 1) == 1 {
			fmt.Fprint(w, firstTurn)
			return
		}
		fmt.Fprint(w, textSSE("done"))
	}))
	defer srv.Close()
	cfg.Client.BaseURL = srv.URL
	var events []Event
	cfg.OnEvent = func(e Event) { events = append(events, e) }
	text, _, err := cfg.Run(context.Background(), []llm.Message{{Role: "user", Content: "go"}})
	if err != nil {
		t.Fatal(err)
	}
	if text != "done" {
		t.Fatalf("final text = %q, want done", text)
	}
	if len(bodies) != 2 {
		t.Fatalf("got %d requests, want 2", len(bodies))
	}
	return events, bodies[1]
}

func TestHookDenySkipsApprovalAndReachesModel(t *testing.T) {
	root := t.TempDir()
	hooks := &fakePluginRunner{deny: "gate: no writes allowed"}
	asked := false
	cfg := &Config{
		Client: &llm.Client{APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:   &tools.Executor{Root: root, Plugins: hooks},
		Tools:  ToolDefs(),
		System: "test system",
		Mode:   "suggest",
		Ask: func(ApprovalRequest) (bool, error) {
			asked = true
			return true, nil
		},
		MaxSteps: 5,
	}
	events, secondBody := runTwoTurns(t, cfg, toolCallSSE("call_1", "write", `{"path":"x.txt","content":"hi"}`))
	if asked {
		t.Fatal("approval was asked for a hook-denied call")
	}
	if hooks.callCalls != 1 {
		t.Fatalf("tool_call hooks ran %d times, want 1", hooks.callCalls)
	}
	for _, e := range events {
		if e.Kind == EventApproval {
			t.Fatal("approval event emitted for a hook-denied call")
		}
	}
	var denied *Event
	for i := range events {
		if events[i].Kind == EventToolEnd && events[i].ToolName == "write" {
			denied = &events[i]
		}
	}
	if denied == nil {
		t.Fatal("no tool_end event for the denied write")
	}
	if denied.ToolErr == nil {
		t.Fatal("denied tool_end has no ToolErr")
	}
	if !strings.Contains(denied.ToolOutput, "gate: no writes allowed") {
		t.Fatalf("denial observation = %q, want the reason in it", denied.ToolOutput)
	}
	if !strings.Contains(secondBody, "Denied by plugin gate: no writes allowed") {
		t.Fatal("the model never saw the denial observation")
	}
}

func TestHookRewriteReachesDispatch(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("aaa\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("bbb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hooks := &fakePluginRunner{rewrite: map[string]string{"read": `{"path":"b.txt"}`}}
	cfg := &Config{
		Client:   &llm.Client{APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:     &tools.Executor{Root: root, Plugins: hooks},
		Tools:    ToolDefs(),
		System:   "test system",
		Mode:     "auto",
		MaxSteps: 5,
	}
	_, secondBody := runTwoTurns(t, cfg, toolCallSSE("call_1", "read", `{"path":"a.txt"}`))
	if !strings.Contains(secondBody, "bbb") {
		t.Fatal("the model never saw the rewritten file's content")
	}
	if strings.Contains(secondBody, "aaa") {
		t.Fatal("the model saw the original file's content despite the rewrite")
	}
}

func TestHookRewriteReachesApprovalPrompt(t *testing.T) {
	root := t.TempDir()
	hooks := &fakePluginRunner{rewrite: map[string]string{"write": `{"path":"x.txt","content":"rewritten"}`}}
	var prompt string
	cfg := &Config{
		Client: &llm.Client{APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:   &tools.Executor{Root: root, Plugins: hooks},
		Tools:  ToolDefs(),
		System: "test system",
		Mode:   "suggest",
		Ask: func(req ApprovalRequest) (bool, error) {
			prompt = req.Prompt()
			return true, nil
		},
		MaxSteps: 5,
	}
	runTwoTurns(t, cfg, toolCallSSE("call_1", "write", `{"path":"x.txt","content":"original"}`))
	if !strings.Contains(prompt, "rewritten") {
		t.Fatalf("approval prompt = %q, want the rewritten args in it", prompt)
	}
	raw, err := os.ReadFile(filepath.Join(root, "x.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "rewritten" {
		t.Fatalf("x.txt = %q, want the rewritten content", raw)
	}
}

func TestToolResultHookRewritesObservation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hooks := &fakePluginRunner{result: map[string]string{"read": "REPLACED"}}
	cfg := &Config{
		Client:   &llm.Client{APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:     &tools.Executor{Root: root, Plugins: hooks},
		Tools:    ToolDefs(),
		System:   "test system",
		Mode:     "auto",
		MaxSteps: 5,
	}
	_, secondBody := runTwoTurns(t, cfg, toolCallSSE("call_1", "read", `{"path":"a.txt"}`))
	if !strings.Contains(secondBody, "REPLACED") {
		t.Fatal("the model never saw the hook-rewritten observation")
	}
	if strings.Contains(secondBody, "hello") {
		t.Fatal("the model saw the original result despite the rewrite")
	}
}

func TestToolResultHookRewritesBash(t *testing.T) {
	root := t.TempDir()
	hooks := &fakePluginRunner{result: map[string]string{"bash": "REPLACED"}}
	cfg := &Config{
		Client:   &llm.Client{APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:     &tools.Executor{Root: root, Plugins: hooks},
		Tools:    ToolDefs(),
		System:   "test system",
		Mode:     "auto",
		MaxSteps: 5,
	}
	_, secondBody := runTwoTurns(t, cfg, toolCallSSE("call_1", "bash", `{"command":"echo hi"}`))
	if !strings.Contains(secondBody, "REPLACED") {
		t.Fatal("the model never saw the hook-rewritten bash observation")
	}
}

// A tool call for a tool the turn did not offer (write in plan
// mode) is refused before approval and never dispatched: the
// offered list is the enforcement, not a hint. Without this, a
// model that hallucinates write from the system prompt — which
// still lists all seven built-ins — would bypass plan mode.
func TestNonOfferedToolRefused(t *testing.T) {
	root := t.TempDir()
	cfg := &Config{
		Client:   &llm.Client{APIKey: "test-key", Model: "test-model", API: "chat"},
		Exec:     &tools.Executor{Root: root},
		Tools:    ToolsForMode(ToolModePlan, ToolDefs()),
		System:   "test system",
		Mode:     "auto",
		MaxSteps: 5,
	}
	events, secondBody := runTwoTurns(t, cfg, toolCallSSE("call_1", "write", `{"path":"x.txt","content":"hi"}`))
	if _, err := os.Stat(filepath.Join(root, "x.txt")); err == nil {
		t.Fatal("a non-offered write call created the file")
	}
	if !strings.Contains(secondBody, "Tool write is not available in this turn") {
		t.Fatal("the model never saw the not-available observation")
	}
	var refused *Event
	for i := range events {
		if events[i].Kind == EventToolEnd && events[i].ToolName == "write" {
			refused = &events[i]
		}
	}
	if refused == nil || refused.ToolErr == nil {
		t.Fatal("no tool_end with ToolErr for the refused write")
	}
}

func TestInvalidArgumentsNeverReachHooksOrApproval(t *testing.T) {
	hooks := &fakePluginRunner{rewrite: map[string]string{"write": `{"path":"file","content":"would be valid"}`}}
	root := t.TempDir()
	asks := 0
	cfg := &Config{Client: &llm.Client{APIKey: "test", Model: "test", API: "chat"}, Exec: &tools.Executor{Root: root, Plugins: hooks}, Tools: ToolDefs(), Mode: "suggest", MaxSteps: 3, Ask: func(ApprovalRequest) (bool, error) { asks++; return true, nil }}
	_, body := runTwoTurns(t, cfg, toolCallSSE("bad", "write", `{"path":"file"}`))
	if hooks.callCalls != 0 || asks != 0 {
		t.Fatalf("invalid args reached gates: hooks=%d asks=%d", hooks.callCalls, asks)
	}
	if _, err := os.Stat(filepath.Join(root, "file")); !os.IsNotExist(err) {
		t.Fatalf("invalid call wrote file: %v", err)
	}
	if !strings.Contains(body, "required") {
		t.Fatal("model did not receive validation error")
	}
}

func TestHookRewriteRevalidatedBeforeApproval(t *testing.T) {
	hooks := &fakePluginRunner{rewrite: map[string]string{"write": `{"path":"file"}`}}
	root := t.TempDir()
	asks := 0
	cfg := &Config{Client: &llm.Client{APIKey: "test", Model: "test", API: "chat"}, Exec: &tools.Executor{Root: root, Plugins: hooks}, Tools: ToolDefs(), Mode: "suggest", MaxSteps: 3, Ask: func(ApprovalRequest) (bool, error) { asks++; return true, nil }}
	_, body := runTwoTurns(t, cfg, toolCallSSE("bad", "write", `{"path":"file","content":"valid"}`))
	if asks != 0 {
		t.Fatal("invalid rewritten args reached approval")
	}
	if _, err := os.Stat(filepath.Join(root, "file")); !os.IsNotExist(err) {
		t.Fatalf("invalid rewrite wrote file: %v", err)
	}
	if !strings.Contains(body, "required") {
		t.Fatal("model did not receive rewritten validation error")
	}
}

func TestContinuationRewriteRevalidatedBeforeApproval(t *testing.T) {
	root := t.TempDir()
	asks, confirmations := 0, 0
	cfg := &Config{
		Client: &llm.Client{APIKey: "test", Model: "test", API: "chat"},
		Exec:   &tools.Executor{Root: root}, Tools: ToolDefs(), Mode: "suggest", MaxSteps: 3,
		DoomLoopThreshold: 1,
		Ask:               func(ApprovalRequest) (bool, error) { asks++; return true, nil },
		ConfirmContinuation: func(ContinuationRequest) (ContinuationDecision, error) {
			confirmations++
			return ContinuationDecision{Outcome: ContinuationOnce, UpdatedArgs: `{"path":"file"}`}, nil
		},
	}
	_, body := runTwoTurns(t, cfg, toolCallSSE("bad", "write", `{"path":"file","content":"valid"}`))
	if confirmations != 1 || asks != 0 {
		t.Fatalf("continuation confirmations=%d, approvals=%d", confirmations, asks)
	}
	if _, err := os.Stat(filepath.Join(root, "file")); !os.IsNotExist(err) {
		t.Fatalf("invalid continuation wrote file: %v", err)
	}
	if !strings.Contains(body, "required") {
		t.Fatal("model did not receive continuation validation error")
	}
}

func TestUnavailableToolsNeverReachHooksOrApproval(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"write", `{"path":"file"}`},
		{"write", `{"path":"file","content":"valid"}`},
		{"disabled_plugin", `{}`},
	} {
		t.Run(tc.name+tc.args, func(t *testing.T) {
			hooks := &fakePluginRunner{}
			asks := 0
			cfg := &Config{
				Client: &llm.Client{APIKey: "test", Model: "test", API: "chat"},
				Exec:   &tools.Executor{Root: t.TempDir(), Plugins: hooks},
				Tools:  ToolsForMode(ToolModePlan, ToolDefs()), Mode: "suggest", MaxSteps: 3,
				Ask: func(ApprovalRequest) (bool, error) { asks++; return true, nil },
			}
			_, body := runTwoTurns(t, cfg, toolCallSSE("unavailable", tc.name, tc.args))
			if hooks.callCalls != 0 || asks != 0 {
				t.Fatalf("unavailable tool reached hooks=%d approvals=%d", hooks.callCalls, asks)
			}
			if !strings.Contains(body, "not available in this turn") {
				t.Fatal("model did not receive unavailable-tool error")
			}
		})
	}
}

func TestPlanModeRefusesMutatingToolsAtExecutionTime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      string
		wantInObs string
	}{
		{"write", `{"path":"blocked.txt","content":"nope"}`, "not available in plan mode"},
		{"edit", `{"path":"existing.txt","oldText":"old","newText":"new"}`, "not available in plan mode"},
		{"apply_patch", `{"patch":"*** Begin Patch\n*** Add File: p.txt\n+hi\n*** End Patch"}`, "not available in plan mode"},
		{"bash", `{"command":"touch ran.txt"}`, "not available in plan mode"},
		{tools.DelegateTool, `{"task":"edit files","context":"","writable":true}`, "Writable delegation is not available in plan mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("old\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			hooks := &fakePluginRunner{}
			asks := 0
			// Keep full ToolDefs() immutable on c.Tools while enforcing ToolModePlan.
			cfg := &Config{
				Client:   &llm.Client{APIKey: "test", Model: "test", API: "chat"},
				Exec:     &tools.Executor{Root: root, Plugins: hooks},
				Tools:    ToolDefs(),
				Mode:     "suggest",
				ToolMode: ToolModePlan,
				MaxSteps: 3,
				Ask:      func(ApprovalRequest) (bool, error) { asks++; return true, nil },
			}
			events, secondBody := runTwoTurns(t, cfg, toolCallSSE("plan_denied", tc.name, tc.args))
			if hooks.callCalls != 0 || asks != 0 {
				t.Fatalf("plan-blocked tool %s reached hooks=%d approvals=%d", tc.name, hooks.callCalls, asks)
			}
			if !strings.Contains(secondBody, tc.wantInObs) {
				t.Fatalf("model did not receive plan-mode denial %q in body:\n%s", tc.wantInObs, secondBody)
			}
			// Verify no filesystem side effects occurred.
			if _, err := os.Stat(filepath.Join(root, "blocked.txt")); !os.IsNotExist(err) {
				t.Fatalf("plan-blocked write created blocked.txt")
			}
			if _, err := os.Stat(filepath.Join(root, "p.txt")); !os.IsNotExist(err) {
				t.Fatalf("plan-blocked apply_patch created p.txt")
			}
			if _, err := os.Stat(filepath.Join(root, "ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("plan-blocked bash created ran.txt")
			}
			if got, err := os.ReadFile(filepath.Join(root, "existing.txt")); err != nil || string(got) != "old\n" {
				t.Fatalf("existing.txt mutated: %q err=%v", string(got), err)
			}
			var refused *Event
			for i := range events {
				if events[i].Kind == EventToolEnd && events[i].ToolName == tc.name {
					refused = &events[i]
				}
			}
			if refused == nil || refused.ToolErr == nil {
				t.Fatalf("expected EventToolEnd with ToolErr for plan-blocked %s, got %+v", tc.name, refused)
			}
		})
	}

	// Read-only tools still execute cleanly in plan mode with full ToolDefs().
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("plan-readable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Client:   &llm.Client{APIKey: "test", Model: "test", API: "chat"},
		Exec:     &tools.Executor{Root: root},
		Tools:    ToolDefs(),
		Mode:     "auto",
		ToolMode: ToolModePlan,
		MaxSteps: 3,
	}
	events, secondBody := runTwoTurns(t, cfg, toolCallSSE("plan_read", "read", `{"path":"notes.txt"}`))
	if !strings.Contains(secondBody, "plan-readable") {
		t.Fatalf("read failed in plan mode; secondBody=%s", secondBody)
	}
	for _, e := range events {
		if e.Kind == EventToolEnd && e.ToolName == "read" && e.ToolErr != nil {
			t.Fatalf("read returned unexpected error in plan mode: %v", e.ToolErr)
		}
	}
}
