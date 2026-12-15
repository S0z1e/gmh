package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTodoPluginRoundTrip(t *testing.T) {
	// The shipped pilot, loaded from the repo tree: add, list, done,
	// and the state file on disk.
	repo := filepath.Join("..", "..", ".agents", "plugins", "todo")
	raw, err := os.ReadFile(filepath.Join(repo, "todo.js"))
	if err != nil {
		t.Skipf("pilot plugin not found (repo layout?): %v", err)
	}
	root := t.TempDir()
	writePlugin(t, root, "todo", "", "todo.js", string(raw))
	manifest, _ := os.ReadFile(filepath.Join(repo, "plugin.json"))
	if err := os.WriteFile(filepath.Join(root, ".agents", "plugins", "todo", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	ctx := context.Background()
	out, err := reg.Call(ctx, "todo_add", `{"text":"buy milk"}`)
	if err != nil || !strings.Contains(out, "#1") || !strings.Contains(out, "buy milk") {
		t.Fatalf("todo_add = %q, %v", out, err)
	}
	if _, err := reg.Call(ctx, "todo_add", `{"text":"call mom"}`); err != nil {
		t.Fatal(err)
	}
	out, err = reg.Call(ctx, "todo_list", `{}`)
	if err != nil || !strings.Contains(out, "buy milk") || !strings.Contains(out, "call mom") {
		t.Fatalf("todo_list = %q, %v", out, err)
	}
	out, err = reg.Call(ctx, "todo_done", `{"id":1}`)
	if err != nil || !strings.Contains(out, "Done todo #1") {
		t.Fatalf("todo_done = %q, %v", out, err)
	}
	out, err = reg.Call(ctx, "todo_list", `{}`)
	if err != nil || !strings.Contains(out, "#1 [done] buy milk") || !strings.Contains(out, "#2 [open] call mom") {
		t.Fatalf("todo_list after done = %q, %v", out, err)
	}
	// State persisted on disk in the data dir.
	data, err := os.ReadFile(filepath.Join(root, ".agents", "plugins", "todo", "data", "todos-default.json"))
	if err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(data, &items); err != nil || len(items) != 2 {
		t.Fatalf("state = %s, %v", data, err)
	}
	// Phase 4: the before_agent_start hook injects the open todos
	// (only #2 is still open) with the plugin prefix added by the
	// registry.
	if got := reg.RunBeforeAgentStartHooks(ctx, "s1", "default"); got != "[plugin todo] Open todos (1): #2 call mom" {
		t.Fatalf("before_agent_start = %q", got)
	}
	// Session-owned state stays isolated and follows a rename.
	currentSession := "s1"
	reg.SessionGetter = func() string { return currentSession }
	if out, err := reg.Call(ctx, "todo_list", `{}`); err != nil || out != "No todos." {
		t.Fatalf("fresh session inherited standalone todos: %q, %v", out, err)
	}
	if _, err := reg.Call(ctx, "todo_add", `{"text":"session todo"}`); err != nil {
		t.Fatal(err)
	}
	currentSession = "s2"
	if got := reg.RunBeforeAgentStartHooks(ctx, currentSession, "default"); got != "" {
		t.Fatalf("new session inherited todos: %q", got)
	}
	reg.RunSessionRenameHooks(ctx, "renamed", "s1")
	currentSession = "renamed"
	if got := reg.RunBeforeAgentStartHooks(ctx, currentSession, "default"); got != "[plugin todo] Open todos (1): #1 session todo" {
		t.Fatalf("renamed session lost todos: %q", got)
	}
	currentSession = "s1"
	if out, err := reg.Call(ctx, "todo_list", `{}`); err != nil || out != "No todos." {
		t.Fatalf("reused session inherited renamed todos: %q, %v", out, err)
	}
	// No todos at all: no contribution.
	root2 := t.TempDir()
	writePlugin(t, root2, "todo", "", "todo.js", string(raw))
	if err := os.WriteFile(filepath.Join(root2, ".agents", "plugins", "todo", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg2, errs := Load(root2, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if got := reg2.RunBeforeAgentStartHooks(ctx, "s1", "default"); got != "" {
		t.Fatalf("before_agent_start with no todos = %q, want empty", got)
	}
}

func TestPlanPluginRoundTrip(t *testing.T) {
	// The shipped pilot, loaded from the repo tree: create/show a
	// plan, and the /plan + /execute commands switching modes.
	repo := filepath.Join("..", "..", ".agents", "plugins", "plan")
	raw, err := os.ReadFile(filepath.Join(repo, "plan.js"))
	if err != nil {
		t.Skipf("pilot plugin not found (repo layout?): %v", err)
	}
	root := t.TempDir()
	writePlugin(t, root, "plan", "", "plan.js", string(raw))
	manifest, _ := os.ReadFile(filepath.Join(repo, "plugin.json"))
	if err := os.WriteFile(filepath.Join(root, ".agents", "plugins", "plan", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	mode := "default"
	reg.ModeSetter = func(name string) error {
		if name != "default" && name != "plan" {
			return fmt.Errorf("unknown tool mode %q", name)
		}
		mode = name
		return nil
	}
	reg.ModeGetter = func() string { return mode }
	ctx := context.Background()
	out, err := reg.Call(ctx, "plan_create", `{"title":"Demo","steps":["one","two"]}`)
	if err != nil || !strings.Contains(out, "Plan: Demo") || !strings.Contains(out, "#1 [open] one") {
		t.Fatalf("plan_create = %q, %v", out, err)
	}
	out, err = reg.Call(ctx, "plan_done", `{"index":1}`)
	if err != nil || !strings.Contains(out, "#1 [done] one") {
		t.Fatalf("plan_done = %q, %v", out, err)
	}
	out, err = reg.CallCommand(ctx, "plan", "")
	if err != nil || out != "Plan mode: read-only. Explore and write a plan with plan_create." || mode != "plan" {
		t.Fatalf("/plan = %q, %v, mode %q", out, err, mode)
	}
	out, err = reg.CallCommand(ctx, "plan", "")
	if err != nil || out != "Already in plan mode." {
		t.Fatalf("/plan again = %q, %v", out, err)
	}
	out, err = reg.CallCommand(ctx, "execute", "")
	if err != nil || out != "Back in default mode." || mode != "default" {
		t.Fatalf("/execute = %q, %v, mode %q", out, err, mode)
	}
	// The state file on disk agrees with the tools.
	stateRaw, err := os.ReadFile(filepath.Join(root, ".agents", "plugins", "plan", "data", "plan-default.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Title string `json:"title"`
		Steps []struct {
			Text string `json:"text"`
			Done bool   `json:"done"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(stateRaw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Title != "Demo" || len(saved.Steps) != 2 || !saved.Steps[0].Done {
		t.Fatalf("plan.json = %+v", saved)
	}
	// Phase 4: the session_before_compact hook asks the summary to
	// keep the plan (step #1 is done, #2 "two" is still open).
	extras := reg.RunSessionBeforeCompactHooks(ctx, "s1", 5)
	if len(extras) != 1 || extras[0] != `[plugin plan] Keep the current plan in the summary — title: "Demo", open steps: two` {
		t.Fatalf("session_before_compact = %q", extras)
	}
	// No plan at all: no contribution.
	root2 := t.TempDir()
	writePlugin(t, root2, "plan", "", "plan.js", string(raw))
	if err := os.WriteFile(filepath.Join(root2, ".agents", "plugins", "plan", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg2, errs := Load(root2, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if extras := reg2.RunSessionBeforeCompactHooks(ctx, "s1", 5); len(extras) != 0 {
		t.Fatalf("session_before_compact with no plan = %q, want none", extras)
	}
}
