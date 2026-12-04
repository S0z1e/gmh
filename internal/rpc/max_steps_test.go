package rpc

import (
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
	"time"

	"minimalharness/internal/agent"
	"minimalharness/internal/app"
)

func setupFreshStepRPCApp(t *testing.T, extraCfg string, maxStepsParam int, toolSteps int) (*app.App, *app.Runner, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Tools []json.RawMessage `json:"tools"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "text/event-stream")
		n := int(calls.Add(1))
		var out strings.Builder
		if len(req.Tools) > 0 && n <= toolSteps {
			args := fmt.Sprintf(`{"path":"t.txt","offset":%d}`, n)
			out.WriteString(sseChunk(map[string]any{"tool_calls": []map[string]any{{
				"index": 0, "id": fmt.Sprintf("call_%d", n), "type": "function",
				"function": map[string]any{"name": "read", "arguments": args},
			}}}, "", nil))
			out.WriteString(sseChunk(map[string]any{}, "tool_calls", map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}))
		} else {
			out.WriteString(sseChunk(map[string]any{"content": "grace-summary"}, "", nil))
			out.WriteString(sseChunk(map[string]any{}, "stop", map[string]any{"prompt_tokens": 20, "completion_tokens": 3, "total_tokens": 23}))
		}
		out.WriteString("data: [DONE]\n\n")
		_, _ = fmt.Fprint(w, out.String())
	}))
	t.Cleanup(srv.Close)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "t.txt"), []byte("theta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{%s"providers":{"mock":{"apiKey":"$OPENAI_API_KEY","baseUrl":%q,"api":"chat","model":"mock"}}}`, extraCfg, srv.URL+"/v1")
	if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := app.Setup(app.Params{
		WorkspaceTrust:             "trust",
		Root:                       root,
		Mode:                       "auto",
		MaxSteps:                   maxStepsParam,
		BackgroundThresholdSeconds: 0,
		DisableBackground:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	runner := &app.Runner{App: a, Print: func(string, ...any) {}}
	return a, runner, &calls
}

func TestRPCDefaultStepLimitSurfacedAndEnforced(t *testing.T) {
	a, runner, calls := setupFreshStepRPCApp(t, "", 0, 60)
	d := startDriver(t, a, runner)
	ready := d.waitFor("ready", 5*time.Second)
	if ready["max_steps"] != float64(agent.DefaultMaxSteps) {
		t.Fatalf("ready max_steps = %v, want %d", ready["max_steps"], agent.DefaultMaxSteps)
	}
	state := d.query(t, "s1", "get_state", nil)
	if state["max_steps"] != float64(agent.DefaultMaxSteps) {
		t.Fatalf("get_state max_steps = %v, want %d", state["max_steps"], agent.DefaultMaxSteps)
	}
	d.send(map[string]any{"id": "p1", "type": "prompt", "message": "keep working"})
	d.waitFor("response", 5*time.Second)
	settled := d.waitFor("agent_settled", 15*time.Second)
	if settled["reason"] != "max_turns" || settled["outcome"] != "incomplete" || settled["text"] != "grace-summary" {
		t.Fatalf("settled = %v", settled)
	}
	if errStr, _ := settled["error"].(string); !strings.Contains(errStr, "step cap reached (50)") {
		t.Fatalf("settled error = %v, want step cap reached (50)", settled["error"])
	}
	if got := calls.Load(); got != 51 {
		t.Fatalf("calls = %d, want 51", got)
	}
	d.quit(t)
}

func TestRPCPositiveOverrideAndConfiguredUnlimited(t *testing.T) {
	t.Run("positive_override_above_default", func(t *testing.T) {
		a, runner, calls := setupFreshStepRPCApp(t, "", 55, 53)
		d := startDriver(t, a, runner)
		ready := d.waitFor("ready", 5*time.Second)
		if ready["max_steps"] != float64(55) {
			t.Fatalf("ready max_steps = %v, want 55", ready["max_steps"])
		}
		state := d.query(t, "s1", "get_state", nil)
		if state["max_steps"] != float64(55) {
			t.Fatalf("get_state max_steps = %v, want 55", state["max_steps"])
		}
		d.send(map[string]any{"id": "p1", "type": "prompt", "message": "run 53 steps"})
		d.waitFor("response", 5*time.Second)
		settled := d.waitFor("agent_settled", 15*time.Second)
		if settled["reason"] != "end_turn" || settled["error"] != nil {
			t.Fatalf("settled = %v", settled)
		}
		if got := calls.Load(); got != 54 {
			t.Fatalf("calls = %d, want 54", got)
		}
		d.quit(t)
	})

	t.Run("configured_unlimited", func(t *testing.T) {
		a, runner, calls := setupFreshStepRPCApp(t, `"maxSteps":0,`, 0, 55)
		d := startDriver(t, a, runner)
		ready := d.waitFor("ready", 5*time.Second)
		if val, ok := ready["max_steps"]; !ok || val != float64(0) {
			t.Fatalf("ready max_steps = %v (present=%v), want 0", val, ok)
		}
		state := d.query(t, "s1", "get_state", nil)
		if val, ok := state["max_steps"]; !ok || val != float64(0) {
			t.Fatalf("get_state max_steps = %v (present=%v), want 0", val, ok)
		}
		d.send(map[string]any{"id": "p1", "type": "prompt", "message": "run 55 steps"})
		d.waitFor("response", 5*time.Second)
		settled := d.waitFor("agent_settled", 15*time.Second)
		if settled["reason"] != "end_turn" || settled["error"] != nil {
			t.Fatalf("settled = %v", settled)
		}
		if got := calls.Load(); got != 56 {
			t.Fatalf("calls = %d, want 56", got)
		}
		d.quit(t)
	})

	t.Run("turn_budget_preempts_step_limit", func(t *testing.T) {
		a, runner, calls := setupFreshStepRPCApp(t, `"turnBudget":{"maxToolCalls":2},`, 5, 10)
		d := startDriver(t, a, runner)
		d.waitFor("ready", 5*time.Second)
		d.send(map[string]any{"id": "p1", "type": "prompt", "message": "run"})
		d.waitFor("response", 5*time.Second)
		settled := d.waitFor("agent_settled", 10*time.Second)
		if settled["reason"] != "budget_exceeded" || settled["outcome"] != "incomplete" {
			t.Fatalf("settled = %v, want budget_exceeded/incomplete", settled)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("calls = %d, want 3", got)
		}
		d.quit(t)
	})
}
