package rpc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/turnbudget"
	"minimalharness/internal/verification"
)

func TestSettledBudgetStopsWithIncompleteOutcome(t *testing.T) {
	for _, approval := range []bool{false, true} {
		t.Run(map[bool]string{false: "tokens", true: "approval_deadline"}[approval], func(t *testing.T) {
			mode := "auto"
			if approval {
				mode = "suggest"
			}
			a, runner, _ := setupTestApp(t, mode, []fakeStep{{kind: "tool", tool: "write", args: map[string]any{"path": "never", "content": "x"}}})
			n := int64(1)
			if approval {
				a.Cfg.TurnBudget = &turnbudget.Policy{MaxDurationSeconds: &n}
			} else {
				a.Cfg.TurnBudget = &turnbudget.Policy{MaxTokens: &n}
			}
			d := startDriver(t, a, runner)
			d.waitFor("ready", 5*time.Second)
			d.send(map[string]any{"id": "p", "type": "prompt", "message": "work"})
			d.waitFor("response", 5*time.Second)
			if approval {
				d.waitFor("approval_request", 5*time.Second)
			}
			settled := d.waitFor("agent_settled", 5*time.Second)
			if settled["reason"] != "budget_exceeded" || settled["outcome"] != "incomplete" || settled["error"] == nil || settled["aborted"] == true {
				t.Fatalf("settled=%v", settled)
			}
			d.quit(t)
		})
	}
}

func TestSettledMissingRatesDoesNotLookLikeAnEnforcedCap(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "an answer"}})
	cost := 1.0
	a.Cfg.TurnBudget = &turnbudget.Policy{MaxCostUSD: &cost, MaxSessionCostUSD: &cost}
	a.Cfg.UsageRates = a.Rates
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)
	d.send(map[string]any{"id": "p", "type": "prompt", "message": "work"})
	d.waitFor("response", 5*time.Second)
	settled := d.waitFor("agent_settled", 10*time.Second)
	if settled["reason"] != "end_turn" || settled["outcome"] != nil || settled["error"] != nil {
		t.Fatalf("unenforced cap changed the outcome: %v", settled)
	}
	budget, _ := settled["budget"].(map[string]any)
	if budget["cost_cap"] != "unenforced" || budget["session_cost_cap"] != "unenforced" || budget["cost_cap_enforced"] != false || budget["session_cost_cap_enforced"] != false || budget["lower_bound"] != true || budget["cost_complete"] != false || budget["limits"] == nil {
		t.Fatalf("settled budget looked enforced: %v", settled["budget"])
	}
	d.send(map[string]any{"id": "state", "type": "get_state"})
	state := d.waitFor("response", 5*time.Second)
	data, _ := state["data"].(map[string]any)
	label, _ := data["budget"].(map[string]any)
	if label["cost_cap"] != "unenforced" || label["cost_cap_enforced"] != false || label["lower_bound"] != true || label["limits"] == nil {
		t.Fatalf("get_state hid the unenforced cap: %v", state)
	}
	d.quit(t)
}

func TestGetStateNoCostCapIsNotEnforced(t *testing.T) {
	a, runner, root := setupTestApp(t, "auto", nil, func(dir string) {
		cfg := fmt.Sprintf(`{"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": %q, "api": "chat", "models": [{"id": "mock", "input": ["text", "image"], "cost": {"input": 3, "output": 15, "cacheRead": 0.3, "cacheWrite": 3.75}}]}}}`, "https://priced.example/v1")
		if err := os.WriteFile(filepath.Join(dir, ".harness.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if root == "" || !a.Rates.BudgetReady() {
		t.Fatalf("priced model was not ready: %+v", a.Rates)
	}
	d := startDriver(t, a, runner)
	ready := d.waitFor("ready", 5*time.Second)
	if _, ok := ready["error"]; ok {
		t.Fatalf("ready carried an error: %v", ready)
	}
	d.send(map[string]any{"id": "state", "type": "get_state"})
	state := d.waitFor("response", 5*time.Second)
	data, _ := state["data"].(map[string]any)
	label, _ := data["budget"].(map[string]any)
	if label["cost_cap"] != "none" || label["session_cost_cap"] != "none" || label["cost_cap_enforced"] == true {
		t.Fatalf("get_state reported no cap as enforced: %v", data["budget"])
	}
	notice, _ := label["no_cost_cap_notice"].(string)
	if notice == "" || label["limits"] == nil {
		t.Fatalf("get_state omitted the no-cost-cap notice or limits: %v", data["budget"])
	}
	d.send(map[string]any{"id": "usage", "type": "usage"})
	usage := d.waitFor("response", 5*time.Second)
	usageData, _ := usage["data"].(map[string]any)
	usageBudget, _ := usageData["budget"].(map[string]any)
	if usageBudget["cost_cap"] != "none" || usageBudget["no_cost_cap_notice"] != notice || usageBudget["limits"] == nil {
		t.Fatalf("usage budget differed from get_state: %v", usageData["budget"])
	}
	sessionID := a.Store.ID
	workspace := a.Root
	d.quit(t)

	again, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: workspace, Mode: "auto", MaxSteps: 10, Resume: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if again.NoCostCapNotice != "" {
		t.Fatalf("notice repeated for the same session: %q", again.NoCostCapNotice)
	}
	againRunner := &app.Runner{App: again, Print: func(string, ...any) {}}
	d2 := startDriver(t, again, againRunner)
	d2.waitFor("ready", 5*time.Second)
	d2.send(map[string]any{"id": "state2", "type": "get_state"})
	state2 := d2.waitFor("response", 5*time.Second)
	data2, _ := state2["data"].(map[string]any)
	label2, _ := data2["budget"].(map[string]any)
	if label2["cost_cap"] != "none" || label2["no_cost_cap_notice"] != nil {
		t.Fatalf("resumed session repeated the notice: %v", data2["budget"])
	}
	d2.quit(t)
}

func TestNoCostCapNoticeStaysSilentWhenACapIsSet(t *testing.T) {
	cost := 1.0
	a, runner, _ := setupTestApp(t, "auto", nil, func(dir string) {
		cfg := fmt.Sprintf(`{"turnBudget":{"maxCostUSD":1},"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": %q, "api": "chat", "models": [{"id": "mock", "cost": {"input": 3, "output": 15, "cacheRead": 0.3, "cacheWrite": 3.75}}]}}}`, "https://priced.example/v1")
		if err := os.WriteFile(filepath.Join(dir, ".harness.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if a.NoCostCapNotice != "" || a.Cfg.TurnBudget == nil || a.Cfg.TurnBudget.MaxCostUSD == nil || *a.Cfg.TurnBudget.MaxCostUSD != cost {
		t.Fatalf("cap was not configured or notice fired: notice=%q policy=%+v", a.NoCostCapNotice, a.Cfg.TurnBudget)
	}
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)
	d.send(map[string]any{"id": "state", "type": "get_state"})
	state := d.waitFor("response", 5*time.Second)
	data, _ := state["data"].(map[string]any)
	label, _ := data["budget"].(map[string]any)
	if label["no_cost_cap_notice"] != nil {
		t.Fatalf("notice appeared with a cap set: %v", data["budget"])
	}
	d.quit(t)
}

func TestSettledStepCapCarriesIncompleteOutcome(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", []fakeStep{
		{kind: "tool", tool: "read", args: map[string]any{"path": "missing"}},
		{kind: "text", text: "still unfinished"},
	})
	a.Cfg.MaxSteps = 1
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)
	d.send(map[string]any{"id": "p", "type": "prompt", "message": "do work"})
	d.waitFor("response", 5*time.Second)
	settled := d.waitFor("agent_settled", 10*time.Second)
	if settled["reason"] != "max_turns" || settled["outcome"] != "incomplete" || settled["error"] == nil {
		t.Fatalf("settled=%v", settled)
	}
	d.quit(t)
}

func TestSettledEndTurnDoesNotAssertCompletion(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "an answer"}})
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)
	d.send(map[string]any{"id": "p", "type": "prompt", "message": "question"})
	d.waitFor("response", 5*time.Second)
	settled := d.waitFor("agent_settled", 10*time.Second)
	if settled["reason"] != "end_turn" || settled["outcome"] != nil {
		t.Fatalf("end_turn claimed task completion: %v", settled)
	}
	d.quit(t)
}

func TestSettledRequiredVerificationOutcomes(t *testing.T) {
	for _, pass := range []bool{true, false} {
		name := "missing"
		if pass {
			name = "passed"
		}
		t.Run(name, func(t *testing.T) {
			steps := []fakeStep{{kind: "tool", tool: "write", args: map[string]any{"path": "input", "content": "one"}}}
			if pass {
				steps = append(steps, fakeStep{kind: "tool", tool: "bash", args: map[string]any{"command": "true"}})
			}
			steps = append(steps, fakeStep{kind: "text", text: "done"})
			a, runner, _ := setupTestApp(t, "auto", steps)
			a.Cfg.Verification = &verification.Policy{Required: []verification.Check{{Name: "test", Command: "true"}}}
			d := startDriver(t, a, runner)
			d.waitFor("ready", 5*time.Second)
			d.send(map[string]any{"id": "p", "type": "prompt", "message": "work"})
			d.waitFor("response", 5*time.Second)
			settled := d.waitFor("agent_settled", 10*time.Second)
			if pass {
				if settled["reason"] != "end_turn" || settled["outcome"] != "completed" || settled["error"] != nil {
					t.Fatalf("settled=%v", settled)
				}
			} else if settled["reason"] != "verification_failed" || settled["outcome"] != "verification_failed" || settled["error"] == nil {
				t.Fatalf("settled=%v", settled)
			}
			d.quit(t)
		})
	}
}
