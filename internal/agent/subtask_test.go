package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"minimalharness/internal/checkpoint"
	"minimalharness/internal/guidance"
	"minimalharness/internal/llm"
	"minimalharness/internal/plugins"
	"minimalharness/internal/session"
	"minimalharness/internal/skills"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
	"minimalharness/internal/verification"
	"minimalharness/internal/workspace"
)

func subtaskConfig(t *testing.T, policy *turnbudget.Policy) *Config {
	t.Helper()
	c := budgetConfig(t, policy)
	openSubtaskTestSession(t, c)
	return c
}

func openSubtaskTestSession(t *testing.T, c *Config) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store, err := session.Open("parent", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c.Session = store
}

type subtaskRequest struct {
	Messages []llm.Message
	Tools    []llm.ToolDef
}

func decodeSubtaskRequest(t *testing.T, body string) subtaskRequest {
	t.Helper()
	var req subtaskRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) == 0 || req.Messages[0].Role != "system" {
		t.Fatal("provider request missing system prompt")
	}
	return req
}

func setSubtaskGuidance(t *testing.T, c *Config, text string) {
	t.Helper()
	id, err := workspace.Identify(c.Exec.Root)
	if err != nil {
		t.Fatal(err)
	}
	c.Exec.Guidance = guidance.ForWorkspace(id)
	putGuidanceFixture(t, c.Exec.Root, "AGENTS.md", text)
}

func installInvestigationPlugin(t *testing.T, c *Config, source string) string {
	t.Helper()
	t.Setenv("HARNESS_PLUGINS", "1")
	dir := filepath.Join(c.Exec.Root, ".agents", "plugins", "policy")
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{"name":"policy","version":"1","description":"test policy","entry":"policy.js"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.js"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	reg, errs := plugins.Load(c.Exec.Root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	c.Exec.Plugins = reg
	return dir
}

func subtaskReceipt(t *testing.T, history []llm.Message) session.SubtaskResult {
	t.Helper()
	var reports []session.SubtaskResult
	for _, m := range history {
		if m.Kind == session.SubtaskResultKind {
			var r session.SubtaskResult
			if err := json.Unmarshal([]byte(m.Content), &r); err != nil {
				t.Fatal(err)
			}
			if m.Role != "tool" || m.InvocationID == "" || m.ToolCallID == "" || r.Transcript == "" {
				t.Fatalf("missing child result identity: %+v", m)
			}
			reports = append(reports, r)
		}
	}
	if len(reports) != 1 {
		t.Fatalf("got %d child results, want one", len(reports))
	}
	return reports[0]
}

func TestDelegateSeparatesHistoryAndChargesParent(t *testing.T) {
	const selected = "inspect the parser"
	const observation = "child-only file observation"
	const task = "locate the parser"
	c := subtaskConfig(t, nil)
	c.UsageRates = llm.Rates{Configured: true, Complete: true, OutputPerMTok: 1}
	c.TraceRequests = true
	c.Tools = slices.DeleteFunc(ToolsForMode(ToolModePlan, c.Tools), func(d llm.ToolDef) bool {
		return d.Function.Name == "grep"
	})
	// A child read must go through the same policy hooks as a parent read.
	dir := installInvestigationPlugin(t, c, `harness.on("tool_call", input => {
		if (input.tool === "read") return {args: {path: "fixture"}};
	});`)
	// Editing the file after admission cannot replace the active policy.
	if err := os.WriteFile(filepath.Join(dir, "policy.js"), []byte(`throw new Error("replacement");`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.Exec.Root, "fixture"), []byte(observation), 0600); err != nil {
		t.Fatal(err)
	}
	long := "Found it. " + strings.Repeat("界", session.MaxSubtaskResultBytes)
	events, bodies, err := runVerification(t, c,
		verificationTool(tools.DelegateTool, map[string]string{"task": task, "context": selected}),
		verificationTool("read", map[string]string{"path": "original"}), textSSE(long), textSSE("parent done"))
	if err != nil || len(bodies) != 4 {
		t.Fatalf("requests=%d err=%v", len(bodies), err)
	}
	request := decodeSubtaskRequest(t, bodies[1])
	if len(request.Messages) != 3 || request.Messages[1].Content != task || request.Messages[2].Content != selected {
		t.Fatalf("unexpected child input: %+v", request.Messages)
	}
	if !toolOffered(request.Tools, "read") || toolOffered(request.Tools, "grep") || toolOffered(request.Tools, "bash") || toolOffered(request.Tools, tools.DelegateTool) {
		t.Fatalf("child tools did not respect parent scope: %v", request.Tools)
	}
	if !strings.Contains(bodies[2], observation) || strings.Contains(bodies[3], observation) || strings.Contains(bodies[3], long) {
		t.Fatal("child and parent request histories leaked into each other")
	}
	if countKind(events, EventDone) != 1 || countKind(events, EventSubtaskStarted) != 1 || events[len(events)-1].Usage.TotalTokens != 76 {
		t.Fatalf("unexpected parent events or usage: %+v", events)
	}
	var requests, usage []string
	var transcript string
	steps := map[string]bool{}
	for _, e := range events {
		if e.Kind == EventTextDelta && strings.Contains(e.Text, "Found it") || e.Kind == EventToolStart && e.ToolName == "read" {
			t.Fatal("child activity appeared in the parent's answer")
		}
		switch e.Kind {
		case EventSubtaskStarted:
			transcript = e.ToolOutputFile
		case EventLLMRequest:
			requests = append(requests, e.StepID)
			steps[e.StepID] = true
		case EventStepUsage:
			usage = append(usage, e.StepID)
		}
	}
	if steps[""] || len(steps) != len(bodies) || !slices.Equal(requests, usage) {
		t.Fatalf("model steps lost their identity: requests=%v usage=%v", requests, usage)
	}
	if err := c.Session.Rename("renamed-parent"); err != nil {
		t.Fatal(err)
	}
	if err := c.Session.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.Open("renamed-parent", session.OpenOptions{Existing: true, Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.Attempts != 4 || totals.Usage.TotalTokens != 76 || c.LastTurnBudget.ToolCalls != 2 {
		t.Fatalf("parent budget=%+v totals=%+v err=%v", c.LastTurnBudget, totals, err)
	}
	if totals.EstimateUSD != .000016 || c.LastTurnBudget.RecordedCostUSD != totals.EstimateUSD {
		t.Fatalf("delivered result cost: parent meter=%g journal=%g", c.LastTurnBudget.RecordedCostUSD, totals.EstimateUSD)
	}
	history, err := session.Load(reopened.ID)
	if err != nil {
		t.Fatal(err)
	}
	r := subtaskReceipt(t, history)
	if r.Transcript != transcript {
		t.Fatalf("restored child transcript %q, live reference %q", r.Transcript, transcript)
	}
	if r.Status != "completed" || !r.Truncated || len(r.Result) > session.MaxSubtaskResultBytes || len(r.Result) <= session.MaxSubtaskResultBytes-utf8.UTFMax || !utf8.ValidString(r.Result) || !strings.HasPrefix(long, r.Result) {
		t.Fatalf("invalid bounded result: status=%s, bytes=%d", r.Status, len(r.Result))
	}
	child, err := os.ReadFile(r.Transcript)
	if err != nil || !strings.Contains(string(child), observation) || !strings.Contains(string(child), long) {
		t.Fatalf("child transcript missing full observations or answer: %v", err)
	}
	parent, err := os.ReadFile(reopened.Path)
	if err != nil || strings.Contains(string(parent), observation) || strings.Contains(string(parent), long) {
		t.Fatalf("parent transcript leaked child history: %v", err)
	}
	state, _, _, err := c.compactState(history)
	if err != nil || !slices.ContainsFunc(state.Artifacts, func(a checkpoint.Artifact) bool { return a.Kind == "transcript" && a.Path == r.Transcript }) {
		t.Fatalf("checkpoint lost child reference: %v", err)
	}
}

func TestDelegateRestoresFinalizedReceiptAfterParentWriteFailure(t *testing.T) {
	c := subtaskConfig(t, nil)
	const draft = "child assistant text before the result hook"
	answer := "reviewed " + strings.Repeat("界", 2000)
	installInvestigationPlugin(t, c, `harness.on("tool_result", input => input.tool === "delegate" ? "reviewed " + "界".repeat(2000) : input.result);`)
	writeErr := errors.New("parent receipt write failed")
	var delivery llm.Message
	appendMessage := storeAppend
	storeAppend = func(s *session.Store, m llm.Message) error {
		if s == c.Session && m.Kind == session.SubtaskResultKind {
			delivery = m
			return writeErr
		}
		return appendMessage(s, m)
	}
	t.Cleanup(func() { storeAppend = appendMessage })
	_, requests, err := runVerification(t, c,
		verificationTool(tools.DelegateTool, map[string]string{"task": "inspect", "context": ""}), textSSE(draft))
	if !errors.Is(err, writeErr) || len(requests) != 2 || delivery.InvocationID == "" {
		t.Fatalf("requests=%d receipt=%q err=%v", len(requests), delivery.InvocationID, err)
	}
	if err := c.Session.Rename("renamed"); err != nil {
		t.Fatal(err)
	}
	if err := c.Session.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reopened, err := session.Open("renamed", session.OpenOptions{Existing: true, Workspace: c.Exec.Root})
		if err != nil {
			t.Fatal(err)
		}
		history, err := reopened.Load()
		if err != nil {
			t.Fatal(err)
		}
		r := subtaskReceipt(t, history)
		if r.Text() != delivery.Content || r.InvocationID != delivery.InvocationID || r.Status != "completed" ||
			!r.Truncated || len(r.Result) < session.MaxSubtaskResultBytes-utf8.UTFMax+1 || !strings.HasPrefix(answer, r.Result) {
			t.Fatal("recovery changed the post-hook result, identity or truncation")
		}
		data, err := os.ReadFile(reopened.Path)
		if err != nil || bytes.Count(data, []byte(`"kind":"subtask_result"`)) != 1 || bytes.Contains(data, []byte(draft)) {
			t.Fatalf("expected one durable parent receipt and no child draft: %v", err)
		}
		totals, err := reopened.UsageTotals()
		if err != nil || totals.Attempts != 2 || totals.Usage.TotalTokens != 38 {
			t.Fatalf("reopen changed the two provider charges: %+v err=%v", totals, err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInvestigationPromptMatchesOfferedTools(t *testing.T) {
	permitted := []string{"read", "grep", "glob", tools.GuidanceTool, tools.GitStatusTool}
	words := regexp.MustCompile(`[\w-]+`)
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"full", permitted},
		{"subset", []string{"grep", "glob"}},
		{"none", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := subtaskConfig(t, nil)
			c.System = SystemPrompt + skills.Listing([]skills.Skill{{Name: "parent-only-skill"}})
			c.Tools = slices.DeleteFunc(c.Tools, func(d llm.ToolDef) bool {
				name := d.Function.Name
				return slices.Contains(permitted, name) && !slices.Contains(tc.want, name)
			})
			const marker = "workspace-guidance-marker"
			setSubtaskGuidance(t, c, marker+strings.Repeat(" ", guidance.PrefixBytes))

			_, bodies, err := runVerification(t, c,
				verificationTool(tools.DelegateTool, map[string]string{"task": "inspect", "context": ""}),
				textSSE("finding"), textSSE("done"))
			if err != nil || len(bodies) != 3 {
				t.Fatalf("requests=%d err=%v", len(bodies), err)
			}
			for _, i := range []int{0, 2} { // Parent before and after delegation.
				if decodeSubtaskRequest(t, bodies[i]).Messages[0].Content != c.System {
					t.Errorf("parent request %d changed its system prompt", i)
				}
			}
			child := decodeSubtaskRequest(t, bodies[1])
			prompt := child.Messages[0].Content
			if len(child.Tools) != len(tc.want) {
				t.Errorf("child offered %d tools, want %d", len(child.Tools), len(tc.want))
			}
			instructions := words.FindAllString(prompt, -1)
			for _, d := range ToolDefs() {
				name := d.Function.Name
				offered := toolOffered(child.Tools, name)
				if offered != slices.Contains(tc.want, name) || offered != slices.Contains(instructions, name) {
					t.Errorf("tool %q offered=%t, child prompt=%q", name, offered, prompt)
				}
			}
			for _, hint := range []string{"parent-only-skill", "Run tests", "Run build and test commands"} {
				if strings.Contains(prompt, hint) {
					t.Errorf("child received parent instruction %q", hint)
				}
			}
			guide := child.Messages[len(child.Messages)-1].Content
			if !strings.Contains(guide, marker) || (!toolOffered(child.Tools, tools.GuidanceTool) && strings.Contains(guide, tools.GuidanceTool)) {
				t.Error("child guidance lost project text or advertised an unavailable continuation")
			}
		})
	}
}

func TestInvestigationGracePromptHasNoTools(t *testing.T) {
	c := subtaskConfig(t, nil)
	c.MaxSteps = 2
	const tail = "continued-guidance-marker"
	setSubtaskGuidance(t, c, strings.Repeat("g", guidance.PrefixBytes)+tail)
	cursor := guidanceCursorFixture(t, c)
	more := guidanceReadCall(t, "continue", cursor, len(tail))
	_, bodies, err := runVerification(t, c,
		verificationTool(tools.DelegateTool, map[string]string{"task": "inspect", "context": ""}),
		budgetSSE("", []llm.ToolCall{more}, newInt(15), true), verificationTool("read", map[string]string{"path": "."}),
		textSSE("finding at the limit"), textSSE("done"))
	if err != nil || len(bodies) != 5 {
		t.Fatalf("requests=%d err=%v", len(bodies), err)
	}
	grace := decodeSubtaskRequest(t, bodies[3])
	if len(grace.Tools) != 0 || !strings.Contains(grace.Messages[0].Content, "No tools are available") || strings.Contains(grace.Messages[0].Content, "grep") {
		t.Errorf("unexpected tool-free prompt: %q", grace.Messages[0].Content)
	}
	if !strings.Contains(bodies[3], tail) || strings.Contains(bodies[3], "use read_guidance") {
		t.Error("tool-free request must retain the guidance the child retrieved without instructing it to fetch more")
	}
}

func TestDelegateRequiresAdmittedPolicyHooks(t *testing.T) {
	c := subtaskConfig(t, nil)
	dir := installInvestigationPlugin(t, c, `
		let register = true;
		try { harness.readFile("disabled"); register = false; } catch (_) {}
		if (register) harness.on("tool_call", input => {
			if (input.tool === "read") return {deny: "protected"};
		});
	`)
	if err := os.WriteFile(filepath.Join(dir, "data", "disabled"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	_, requests, err := runVerification(t, c,
		verificationTool(tools.DelegateTool, map[string]string{"task": "inspect", "context": ""}),
		textSSE("parent done"))
	if err != nil || len(requests) != 2 {
		t.Fatalf("requests=%d err=%v", len(requests), err)
	}
	history, err := session.Load(c.Session.ID)
	if err != nil {
		t.Fatal(err)
	}
	r := subtaskReceipt(t, history)
	if r.Status != "failed" || !strings.Contains(r.Result, "hooks for plugin policy changed") {
		t.Fatalf("missing hook did not stop the child before dispatch: %+v", r)
	}
}

func TestDelegateReadWithVerificationAndRunningWorkspaceJob(t *testing.T) {
	c := subtaskConfig(t, nil)
	c.Verification = &verification.Policy{Required: []verification.Check{{Name: "test", Command: "true"}}}
	c.Exec.SwitchSession("other")
	job, err := c.Exec.BashBackground(context.Background(), tools.BashArgs{Command: "sleep 30", Background: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { job.Cancel(); <-job.Done() }()
	c.Exec.SwitchSession(c.Session.ID)
	if err := os.WriteFile(filepath.Join(c.Exec.Root, "fixture"), []byte("found"), 0600); err != nil {
		t.Fatal(err)
	}
	_, bodies, err := runVerification(t, c,
		verificationTool(tools.DelegateTool, map[string]string{"task": "inspect fixture", "context": ""}),
		verificationTool("read", map[string]string{"path": "fixture"}), textSSE("found"), textSSE("done"))
	if err != nil || c.LastTerminalReason != TerminalEndTurn || len(bodies) != 4 {
		t.Fatalf("read-only delegation: reason=%s requests=%d err=%v", c.LastTerminalReason, len(bodies), err)
	}
}

func TestDelegateEnforcesRemainingBudgetBeforeChildActions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy *turnbudget.Policy
	}{
		{"turn tokens", &turnbudget.Policy{MaxTokens: capInt(20)}},
		{"session tokens", &turnbudget.Policy{MaxSessionTokens: capInt(20)}},
		{"turn cost", &turnbudget.Policy{MaxCostUSD: capUSD(2)}},
		{"session cost", &turnbudget.Policy{MaxSessionCostUSD: capUSD(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := subtaskConfig(t, tc.policy)
			c.UsageRates = llm.Rates{InputPerMTok: 100000, OutputPerMTok: 100000, CachedPerMTok: 100000, Configured: true, Complete: true}
			events, bodies, err := runVerification(t, c,
				verificationTool(tools.DelegateTool, map[string]string{"task": "find file", "context": ""}),
				verificationTool("read", map[string]string{"path": "fixture"}))
			requireBudgetStop(t, c, events, err, TerminalBudgetExceeded)
			if len(bodies) != 2 || c.LastTurnBudget.ReportedTokens != 30 || c.LastTurnBudget.ToolCalls != 1 {
				t.Fatalf("child bypassed parent budget: requests=%d, budget=%+v", len(bodies), c.LastTurnBudget)
			}
			history, err := session.Load(c.Session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if r := subtaskReceipt(t, history); r.Status != "failed" || r.Reason != string(TerminalBudgetExceeded) {
				t.Fatalf("budget stop not retained: %+v", r)
			}
		})
	}
}

func TestDelegateDeadlineInterruptsChildDialog(t *testing.T) {
	c := subtaskConfig(t, &turnbudget.Policy{MaxDurationSeconds: capInt(4)})
	c.Mode = "suggest"
	c.Ask = func(req ApprovalRequest) (bool, error) {
		<-req.Context.Done()
		return false, req.Context.Err()
	}
	_, requests, err := runVerification(t, c,
		verificationTool(tools.DelegateTool, map[string]string{"task": "inspect git status", "context": ""}),
		verificationTool(tools.GitStatusTool, map[string]any{}), textSSE("parent done"))
	if err != nil || c.LastTerminalReason != TerminalEndTurn || len(requests) != 3 {
		t.Fatalf("parent reason=%s requests=%d err=%v", c.LastTerminalReason, len(requests), err)
	}
	history, err := session.Load(c.Session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := subtaskReceipt(t, history); r.Status != "failed" || r.Reason != "child_deadline" {
		t.Fatalf("cooperative deadline ended as %+v", r)
	}
}

func TestDelegateRefusesWritesAndOutsideWorkspaceReads(t *testing.T) {
	c := subtaskConfig(t, nil)
	outside := filepath.Join(t.TempDir(), "private")
	const secret = "outside-workspace-marker"
	if err := os.WriteFile(outside, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	_, bodies, err := runVerification(t, c,
		verificationTool(tools.DelegateTool, map[string]string{"task": "inspect", "context": ""}),
		verificationWrite("changed", "unexpected"), verificationTool("read", map[string]string{"path": outside}),
		textSSE("no access"), textSSE("done"))
	if err != nil || len(bodies) != 5 {
		t.Fatalf("requests=%d err=%v", len(bodies), err)
	}
	if !strings.Contains(bodies[2], "write is not available") || strings.Contains(bodies[3], secret) || !strings.Contains(bodies[3], "Error:") {
		t.Fatal("child failed to enforce its tool or workspace boundary")
	}
	if _, err := os.Stat(filepath.Join(c.Exec.Root, "changed")); !os.IsNotExist(err) {
		t.Fatalf("child's rejected write changed the workspace: %v", err)
	}
}

func TestDelegateWithoutApprovalPromptReturnsToParent(t *testing.T) {
	for _, tc := range []struct {
		name, wantNote string
		headless, deny bool
	}{
		{"print mode", "unavailable in print mode", true, false},
		{"deny instead of prompt", "policy denied", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := subtaskConfig(t, nil)
			// Host Git metadata requires approval even in sandboxed auto mode.
			c.Exec.Sandbox, c.Headless, c.DenyInsteadOfPrompt = true, tc.headless, tc.deny
			c.Ask = func(ApprovalRequest) (bool, error) {
				t.Fatal("policy-disabled approval prompted the user")
				return false, nil
			}
			const observation = "parent follow-up content"
			if err := os.WriteFile(filepath.Join(c.Exec.Root, "fixture"), []byte(observation), 0600); err != nil {
				t.Fatal(err)
			}
			_, bodies, err := runVerification(t, c,
				verificationTool(tools.DelegateTool, map[string]string{"task": "inspect Git status", "context": ""}),
				verificationTool(tools.GitStatusTool, map[string]string{}),
				verificationTool("read", map[string]string{"path": "fixture"}), textSSE("parent done"))
			if err != nil || c.LastTerminalReason != TerminalEndTurn || len(bodies) != 4 ||
				!strings.Contains(bodies[2], "approval_unavailable") || !strings.Contains(bodies[3], observation) {
				t.Fatalf("parent follow-up: reason=%s requests=%d err=%v", c.LastTerminalReason, len(bodies), err)
			}
			history, err := c.Session.Load()
			if err != nil {
				t.Fatal(err)
			}
			r := subtaskReceipt(t, history)
			if r.Status != "cancelled" || r.Reason != "approval_unavailable" {
				t.Fatalf("child receipt = %+v", r)
			}
			child := &session.Store{Path: r.Transcript}
			data, err := os.ReadFile(child.AuditPath())
			if err != nil {
				t.Fatal(err)
			}
			decision := decodeSingleAuditEntry(t, data)
			if decision.Tool != tools.GitStatusTool || decision.OutcomeSource != tools.AuditSourcePolicy ||
				decision.Disposition != tools.AuditDispositionDenied || !strings.Contains(decision.Reason, tc.wantNote) {
				t.Fatalf("child approval = %+v", decision)
			}
		})
	}
}

func TestDelegateTranscriptCreationFailureStopsParent(t *testing.T) {
	c := subtaskConfig(t, nil)
	family := filepath.Join(session.Dir(), c.Session.OutputID())
	if err := os.MkdirAll(family, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(family, "subtasks"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, bodies, err := runVerification(t, c, verificationTool(tools.DelegateTool, map[string]string{"task": "inspect", "context": ""}))
	if err == nil || !strings.Contains(err.Error(), "create subtask transcript") || c.LastTerminalReason != TerminalError || len(bodies) != 1 {
		t.Fatalf("transcript failure: reason=%s requests=%d err=%v", c.LastTerminalReason, len(bodies), err)
	}
}
