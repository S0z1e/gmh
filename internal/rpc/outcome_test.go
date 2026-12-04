package rpc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/config"
	"minimalharness/internal/llm"
	"minimalharness/internal/turnbudget"
	"minimalharness/internal/verification"
)

func f64(v float64) *float64 { return &v }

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

func TestManualCompactionBudgetStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		strict     bool
		wantTokens float64
	}{
		{name: "fallback", wantTokens: float64(turnbudget.DefaultMaxTokens)},
		{name: "strict", strict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "summary"}})
			a.History = []llm.Message{{Role: "user", Content: "work"}}
			a.Cfg.TurnBudget = &turnbudget.Policy{MaxCostUSD: f64(1), StrictMetering: &tc.strict}
			a.Cfg.UsageRates = llm.Rates{}
			d := startDriver(t, a, runner)
			d.waitFor("ready", 5*time.Second)
			d.send(map[string]any{"id": "compact", "type": "compact"})
			if tc.strict {
				resp := d.waitFor("error", 5*time.Second)
				data, _ := resp["data"].(map[string]any)
				if resp["id"] != "compact" || data["reason"] != "budget_unavailable" {
					t.Fatalf("compact response = %v", resp)
				}
			} else {
				d.waitFor("compacted", 5*time.Second)
				d.waitFor("response", 5*time.Second)
			}
			state := d.query(t, "state", "get_state", nil)
			budget, _ := state["budget"].(map[string]any)
			limits, _ := budget["limits"].(map[string]any)
			if budget["cost_cap"] != "unenforced" || limits["tokens"] != tc.wantTokens {
				t.Fatalf("compaction budget = %v, want unenforced with token limit %v", budget, tc.wantTokens)
			}
			d.quit(t)
		})
	}
}

func TestGetStateNoCostCapIsNotEnforced(t *testing.T) {
	a, runner, root := setupTestApp(t, "auto", nil, func(dir string) { writePricedHarness(t, dir) })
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
	if label["limits"] == nil {
		t.Fatalf("get_state omitted limits: %v", data["budget"])
	}
	notice := d.waitFor("notice", 5*time.Second)
	text, _ := notice["text"].(string)
	if text == "" || notice["error"] != nil || notice["status"] != "info" {
		t.Fatalf("missing one-time info notice: %v", notice)
	}
	d.send(map[string]any{"id": "usage", "type": "usage"})
	usage := d.waitFor("response", 5*time.Second)
	usageData, _ := usage["data"].(map[string]any)
	usageBudget, _ := usageData["budget"].(map[string]any)
	if usageBudget["cost_cap"] != "none" || usageBudget["session_cost_cap"] != "none" || usageBudget["limits"] == nil || usageBudget["no_cost_cap_notice"] != nil {
		t.Fatalf("usage repeated the notice or hid the none state: %v", usageData["budget"])
	}
	for _, pending := range d.pending {
		if pending["type"] == "notice" {
			t.Fatalf("notice repeated before the next query: %v", pending)
		}
	}
	sessionID := a.Store.ID
	workspace := a.Root
	d.quit(t)

	again, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: workspace, Mode: "auto", MaxSteps: 10, Resume: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if again.CostCapNotice != "" {
		t.Fatalf("notice repeated for the same session: %q", again.CostCapNotice)
	}
	againRunner := &app.Runner{App: again, Print: func(string, ...any) {}}
	d2 := startDriver(t, again, againRunner)
	d2.waitFor("ready", 5*time.Second)
	d2.send(map[string]any{"id": "state2", "type": "get_state"})
	state2 := d2.waitFor("response", 5*time.Second)
	data2, _ := state2["data"].(map[string]any)
	label2, _ := data2["budget"].(map[string]any)
	if label2["cost_cap"] != "none" || label2["session_cost_cap"] != "none" || label2["limits"] == nil {
		t.Fatalf("resumed session hid the none state: %v", data2["budget"])
	}
	for _, pending := range d2.pending {
		if pending["type"] == "notice" {
			t.Fatalf("resumed session repeated the notice: %v", pending)
		}
	}
	d2.quit(t)
}

func TestCostCapNoticeFollowsModelAndSession(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", nil)
	if a.CostCapNotice != "" {
		t.Fatal("unpriced model announced a no-cost-cap notice")
	}
	addPricedMockModel(t, a)
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)
	d.send(map[string]any{"id": "m1", "type": "set_model", "model": "priced"})
	resp := d.waitFor("response", 5*time.Second)
	if resp["error"] != nil {
		t.Fatalf("set_model failed: %v", resp)
	}
	notice := d.waitFor("notice", 5*time.Second)
	if notice["text"] == "" || notice["error"] != nil {
		t.Fatalf("switching to a priced model did not notice: %v", notice)
	}
	old := a.Store.ID
	d.send(map[string]any{"id": "n1", "type": "new_session"})
	created := d.waitFor("response", 5*time.Second)
	createdData, _ := created["data"].(map[string]any)
	if created["error"] != nil || createdData["session"] == old {
		t.Fatalf("new_session did not start a session: %v", created)
	}
	again := d.waitFor("notice", 5*time.Second)
	text, _ := again["text"].(string)
	if text == "" || text == notice["text"] {
		t.Fatalf("new session did not get its own notice: old=%v new=%v", notice, again)
	}
	d.quit(t)
}

func TestGetStateLabelsCapsIndependentlyBeforeATurn(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", nil, func(dir string) {
		writePricedHarness(t, dir)
		path := filepath.Join(dir, ".harness.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data = append([]byte(`{"turnBudget":{"maxSessionCostUSD":1},`), data[1:]...)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)
	d.send(map[string]any{"id": "state", "type": "get_state"})
	state := d.waitFor("response", 5*time.Second)
	data, _ := state["data"].(map[string]any)
	label, _ := data["budget"].(map[string]any)
	if label["cost_cap"] != "none" || label["session_cost_cap"] != "enforced" || label["limits"] == nil {
		t.Fatalf("pre-turn labels were not independent: %v", data["budget"])
	}
	notice := d.waitFor("notice", 5*time.Second)
	text, _ := notice["text"].(string)
	if !strings.Contains(text, "no turn cost cap") || strings.Contains(text, "session cost cap configured") || notice["status"] != "info" {
		t.Fatalf("session cap suppressed the missing turn-cap notice: %v", notice)
	}
	d.quit(t)
}

func TestCostCapNoticeStaysSilentWhenBothCapsAreSet(t *testing.T) {
	cost := 1.0
	a, runner, _ := setupTestApp(t, "auto", nil, func(dir string) {
		writePricedHarness(t, dir)
		path := filepath.Join(dir, ".harness.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data = append([]byte(`{"turnBudget":{"maxCostUSD":1,"maxSessionCostUSD":1},`), data[1:]...)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if a.CostCapNotice != "" || a.Cfg.TurnBudget == nil || a.Cfg.TurnBudget.MaxCostUSD == nil || *a.Cfg.TurnBudget.MaxCostUSD != cost || a.Cfg.TurnBudget.MaxSessionCostUSD == nil {
		t.Fatalf("cap was not configured or notice fired: notice=%q policy=%+v", a.CostCapNotice, a.Cfg.TurnBudget)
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

func TestSwitchModelRelabelsTheStoredCap(t *testing.T) {
	a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "an answer"}})
	cost := 1.0
	a.Cfg.TurnBudget = &turnbudget.Policy{MaxCostUSD: &cost}
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)
	d.send(map[string]any{"id": "p", "type": "prompt", "message": "work"})
	d.waitFor("response", 5*time.Second)
	settled := d.waitFor("agent_settled", 10*time.Second)
	budget, _ := settled["budget"].(map[string]any)
	if budget["cost_cap"] != "unenforced" {
		t.Fatalf("unpriced turn was not unenforced: %v", settled["budget"])
	}
	addPricedMockModel(t, a)
	d.send(map[string]any{"id": "m1", "type": "set_model", "model": "priced"})
	if resp := d.waitFor("response", 5*time.Second); resp["error"] != nil {
		t.Fatalf("set_model failed: %v", resp)
	}
	d.send(map[string]any{"id": "state", "type": "get_state"})
	state := d.waitFor("response", 5*time.Second)
	data, _ := state["data"].(map[string]any)
	label, _ := data["budget"].(map[string]any)
	if label["cost_cap"] != "enforced" || label["recorded_cost_usd"] == nil && label["reported_tokens"] == nil {
		t.Fatalf("model switch left the old enforcement label: %v", data["budget"])
	}
	d.quit(t)
}

func TestCostCapNoticeSurvivesRename(t *testing.T) {
	a, _, root := setupTestApp(t, "auto", nil, func(dir string) {
		writePricedHarness(t, dir)
	})
	if a.CostCapNotice == "" {
		t.Fatal("priced session did not record the notice")
	}
	if err := a.RenameSession(a.Store.ID, "renamed-cap"); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 10, Resume: "renamed-cap"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	if again.CostCapNotice != "" {
		t.Fatalf("renamed session repeated the notice: %q", again.CostCapNotice)
	}
}

func addPricedMockModel(t *testing.T, a *app.App) {
	t.Helper()
	prov, ok := a.Config.Select("mock")
	if !ok {
		t.Fatal("mock provider missing")
	}
	prov.Models = append(prov.Models, config.Model{
		ID: "priced", API: "chat",
		Cost: &config.ModelCost{Input: f64(3), Output: f64(15), CacheRead: f64(0.3), CacheWrite: f64(3.75)},
	})
	a.Config.Providers["mock"] = prov
}

func writePricedHarness(t *testing.T, dir string) {
	t.Helper()
	cfg := fmt.Sprintf(`{"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": %q, "api": "chat", "models": [{"id": "mock", "input": ["text", "image"], "cost": {"input": 3, "output": 15, "cacheRead": 0.3, "cacheWrite": 3.75}}]}}}`, "https://priced.example/v1")
	if err := os.WriteFile(filepath.Join(dir, ".harness.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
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
