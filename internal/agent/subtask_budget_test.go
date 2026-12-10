package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"minimalharness/internal/approvalmode"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

func delegateSSE() string {
	return toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
}

func savedSubtask(t *testing.T, c *Config) session.SubtaskResult {
	t.Helper()
	history, err := c.Session.Load()
	if err != nil {
		t.Fatal(err)
	}
	return subtaskReceipt(t, history)
}

func TestDelegateReservesParentFollowup(t *testing.T) {
	// After the 15-token delegation, the child reads once (15 tokens).
	// Its next 15-token reply hits the share exactly or overshoots it.
	for _, tc := range []struct {
		name, reason string
		policy       turnbudget.Policy
	}{
		{"turn tokens", "child_token_limit", turnbudget.Policy{MaxTokens: capInt(75)}},
		{"session tokens", "child_token_limit", turnbudget.Policy{MaxSessionTokens: capInt(97)}},
		{"turn cost", "child_cost_limit", turnbudget.Policy{MaxCostUSD: capUSD(7.5)}},
		{"session cost", "child_cost_limit", turnbudget.Policy{MaxSessionCostUSD: capUSD(9.7)}},
		{"tool batch", "child_tool_limit", turnbudget.Policy{MaxToolCalls: capInt(5)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := subtaskConfig(t, &tc.policy)
			c.UsageRates = llm.Rates{Configured: true, Complete: true, Source: "test", InputPerMTok: 100000, CachedPerMTok: 100000, OutputPerMTok: 100000}
			for name, contents := range map[string]string{"child": "child read succeeded", "parent": "parent read succeeded"} {
				if err := os.WriteFile(filepath.Join(c.Exec.Root, name), []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// All cases start with the same 23-token ($2.30) session baseline.
			if _, _, err := runVerification(t, c, textSSE("previous turn")); err != nil {
				t.Fatal(err)
			}
			batch := []llm.ToolCall{
				budgetCall("refuse-1", "read", `{"path":"parent"}`),
				budgetCall("refuse-2", "read", `{"path":"parent"}`),
			}
			events, bodies, err := runVerification(t, c, delegateSSE(),
				toolCallSSE("child-read", "read", `{"path":"child"}`), budgetSSE("", batch, newInt(15), true),
				budgetSSE("", []llm.ToolCall{budgetCall("parent-read", "read", `{"path":"parent"}`)}, newInt(1), true),
				textSSE("parent done"))
			if err != nil || c.LastTerminalReason != TerminalEndTurn || len(bodies) != 5 {
				t.Fatalf("requests=%d reason=%s err=%v", len(bodies), c.LastTerminalReason, err)
			}
			if !strings.Contains(bodies[2], "child read succeeded") || !strings.Contains(bodies[3], tc.reason) || !strings.Contains(bodies[4], "parent read succeeded") {
				t.Fatal("child read, saved outcome, or parent follow-up missing from provider requests")
			}
			r := savedSubtask(t, c)
			transcript, err := os.ReadFile(r.Transcript)
			if err != nil || r.Status != "failed" || r.Reason != tc.reason ||
				strings.Contains(string(transcript), "parent read succeeded") || strings.Count(string(transcript), `"kind":"task_outcome"`) != 1 {
				t.Fatalf("child receipt=%+v, transcript=%s err=%v", r, transcript, err)
			}
			totals, err := c.Session.UsageTotals()
			if err != nil || totals.Attempts != 6 || totals.Usage.TotalTokens != 92 || totals.EstimateUSD != 9.2 ||
				c.LastTurnBudget.ReportedTokens != 69 || c.LastTurnBudget.ToolCalls != 3 || events[len(events)-1].Usage.TotalTokens != 69 {
				t.Fatalf("ledger=%+v, turn=%+v err=%v", totals, c.LastTurnBudget, err)
			}
		})
	}
}

func TestDelegateDeclinesBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		policy       turnbudget.Policy
	}{
		{"last token", "child_token_limit", turnbudget.Policy{MaxTokens: capInt(16)}},
		{"last session token", "child_token_limit", turnbudget.Policy{MaxSessionTokens: capInt(16)}},
		{"last tool slot", "child_tool_limit", turnbudget.Policy{MaxToolCalls: capInt(2)}},
		{"spent tool slots", "child_tool_limit", turnbudget.Policy{MaxToolCalls: capInt(1)}},
		{"missing pricing", "child_pricing_unavailable", turnbudget.Policy{MaxSessionCostUSD: capUSD(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := subtaskConfig(t, &tc.policy)
			_, bodies, err := runVerification(t, c, delegateSSE(), budgetSSE("parent done", nil, newInt(1), true))
			if err != nil || len(bodies) != 2 || c.LastTerminalReason != TerminalEndTurn || !strings.Contains(bodies[1], tc.reason) {
				t.Fatalf("parent follow-up: reason=%s requests=%d err=%v", c.LastTerminalReason, len(bodies), err)
			}
			if r := savedSubtask(t, c); r.Status != "failed" || r.Reason != tc.reason {
				t.Fatalf("unexpected receipt: %+v", r)
			}
			totals, err := c.Session.UsageTotals()
			if err != nil || totals.Attempts != 2 || totals.Usage.TotalTokens != 16 || c.LastTurnBudget.ToolCalls != 1 {
				t.Fatalf("declined child consumed budget: %+v %v", totals, err)
			}
			if tc.policy.MaxSessionCostUSD != nil && c.LastTurnBudget.SessionCostCap != turnbudget.CostCapUnenforced {
				t.Fatal("unpriced session cap lost its metering status")
			}
		})
	}
}

func TestDelegateChargesRetryAndToolFreeFinalAttempt(t *testing.T) {
	c := subtaskConfig(t, &turnbudget.Policy{MaxTokens: capInt(103)})
	c.MaxSteps = 2
	if err := os.WriteFile(filepath.Join(c.Exec.Root, "fixture"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	// The retryable partial stream and two reads use 35 of 44 child
	// tokens. The tool-free final attempt reports another 10.
	events, bodies, err := runVerification(t, c, delegateSSE(),
		toolCallSSE("read-1", "read", `{"path":"fixture"}`), budgetSSE("partial", nil, newInt(5), false),
		toolCallSSE("read-2", "read", `{"path":"fixture"}`), budgetSSE("child summary", nil, newInt(10), true), textSSE("parent done"))
	if err != nil || len(bodies) != 6 || c.LastTerminalReason != TerminalEndTurn {
		t.Fatalf("requests=%d err=%v reason=%s", len(bodies), err, c.LastTerminalReason)
	}
	var final struct{ Tools []llm.ToolDef }
	if err := json.Unmarshal([]byte(bodies[4]), &final); err != nil || len(final.Tools) != 0 || !strings.Contains(bodies[4], "reached the step limit") {
		t.Fatal("child's final attempt did not use the tool-free step-limit path")
	}
	if r := savedSubtask(t, c); r.Reason != "child_token_limit" || !strings.Contains(bodies[5], r.Reason) {
		t.Fatalf("parent did not receive the child's budget stop: %+v", r)
	}
	totals, err := c.Session.UsageTotals()
	if err != nil || totals.Attempts != 6 || totals.Usage.TotalTokens != 83 ||
		c.LastTurnBudget.ReportedTokens != 83 || events[len(events)-1].Usage.TotalTokens != 83 {
		t.Fatalf("final and retried usage: ledger=%+v turn=%+v err=%v", totals, c.LastTurnBudget, err)
	}
}

func TestDelegateApprovalSpendsLastChildTokens(t *testing.T) {
	// Delegation costs 15. The 15-token tool request and the 23-token
	// approval response together use the child's exact 38-token share.
	c := subtaskConfig(t, &turnbudget.Policy{MaxToolCalls: capInt(3), MaxTokens: capInt(91)})
	c.SetApprovalMode(approvalmode.ApproveForMe)
	_, bodies, err := runVerification(t, c, delegateSSE(),
		toolCallSSE("status", tools.GitStatusTool, "{}"), textSSE("APPROVE"), textSSE("parent done"))
	if err != nil || len(bodies) != 4 || !strings.Contains(bodies[2], "arguments_json") || !strings.Contains(bodies[3], "child_token_limit") {
		t.Fatalf("requests=%d reason=%s err=%v", len(bodies), c.LastTerminalReason, err)
	}
	r := savedSubtask(t, c)
	transcript, err := os.ReadFile(r.Transcript)
	if err != nil || r.Reason != "child_token_limit" || !strings.Contains(string(transcript), `"kind":"not_executed"`) {
		t.Fatalf("approved tool at the limit: receipt=%+v err=%v", r, err)
	}
	totals, err := c.Session.UsageTotals()
	if err != nil || totals.Attempts != 4 || totals.Usage.TotalTokens != 76 || c.LastTurnBudget.ReportedTokens != 76 {
		t.Fatalf("approval accounting: %+v %v", totals, err)
	}
}

func TestDelegateApprovesLastReservedToolSlot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	c := budgetConfig(t, &turnbudget.Policy{MaxToolCalls: capInt(3)})
	c.SetApprovalMode(approvalmode.ApproveForMe)
	const branch = "child-status-fixture"
	if out, err := exec.Command("git", "-C", c.Exec.Root, "init", "-b", branch).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	openSubtaskTestSession(t, c)
	// One slot for delegate, one for the child, one for the parent. The
	// automatic review bills a provider request against the reserved call.
	_, bodies, err := runVerification(t, c, delegateSSE(),
		toolCallSSE("status", tools.GitStatusTool, "{}"), textSSE("APPROVE"),
		toolCallSSE("parent-read", "read", `{"path":".git/HEAD"}`), textSSE("parent done"))
	if err != nil || len(bodies) != 5 || c.LastTerminalReason != TerminalEndTurn ||
		!strings.Contains(bodies[2], "arguments_json") || !strings.Contains(bodies[3], "child_tool_limit") ||
		!strings.Contains(bodies[4], "refs/heads/"+branch) {
		t.Fatalf("expected one approval and a parent follow-up: requests=%d reason=%s err=%v", len(bodies), c.LastTerminalReason, err)
	}
	r := savedSubtask(t, c)
	transcript, err := os.ReadFile(r.Transcript)
	if err != nil || r.Reason != "child_tool_limit" || !strings.Contains(string(transcript), branch) {
		t.Fatalf("approved git_status result missing from child transcript: receipt=%+v err=%v", r, err)
	}
	totals, err := c.Session.UsageTotals()
	if err != nil || totals.Attempts != 5 || totals.Usage.TotalTokens != 91 ||
		c.LastTurnBudget.ReportedTokens != 91 || c.LastTurnBudget.ToolCalls != 3 {
		t.Fatalf("last-slot approval accounting: ledger=%+v turn=%+v err=%v", totals, c.LastTurnBudget, err)
	}
}

func TestDelegateIncompleteUsageKeepsParentMeteringPolicy(t *testing.T) {
	for _, strict := range []bool{false, true} {
		name := "best effort"
		if strict {
			name = "strict"
		}
		t.Run(name, func(t *testing.T) {
			c := subtaskConfig(t, &turnbudget.Policy{StrictMetering: capBool(strict)})
			events, bodies, err := runVerification(t, c, delegateSSE(),
				budgetSSE("unmetered child", nil, nil, true), textSSE("parent done"))
			wantReason, attempts, tokens := "child_usage_unavailable", 3, 38
			if strict {
				requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)
				wantReason, attempts, tokens = string(TerminalBudgetUnavailable), 2, 15
			} else if err != nil || c.LastTerminalReason != TerminalEndTurn {
				t.Fatalf("parent stopped on a single gap: %v", err)
			}
			if r := savedSubtask(t, c); r.Status != "failed" || r.Reason != wantReason {
				t.Fatalf("wrong metering outcome: %+v", r)
			}
			totals, err := c.Session.UsageTotals()
			if err != nil || len(bodies) != attempts || totals.Attempts != attempts || totals.UnreportedAttempts != 1 ||
				totals.Usage.TotalTokens != tokens || c.LastTurnBudget.TokensComplete {
				t.Fatalf("requests=%d ledger=%+v err=%v", len(bodies), totals, err)
			}
		})
	}
}

func TestDelegateDeadlineInterruptsStalledProvider(t *testing.T) {
	// Use a real provider connection because the investigation runs in its
	// own process. Its half-turn deadline leaves time for a parent follow-up.
	c := subtaskConfig(t, &turnbudget.Policy{MaxDurationSeconds: capInt(4)})
	var requests atomic.Int32
	started := make(chan string, 1)
	c.OnEvent = func(e Event) {
		if e.Kind == EventSubtaskStarted {
			started <- e.InvocationID
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch requests.Add(1) {
		case 1:
			fmt.Fprint(w, delegateSSE())
		case 2:
			<-r.Context().Done()
		case 3:
			if !strings.Contains(string(body), "child_deadline") {
				t.Errorf("parent did not receive the timeout: %s", body)
			}
			fmt.Fprint(w, textSSE("parent done"))
		default:
			t.Error("unexpected provider request")
		}
	}))
	defer srv.Close()
	c.Client = &llm.Client{API: "chat", APIKey: "fake", Model: "fake", BaseURL: srv.URL}
	text, usage, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" || requests.Load() != 3 || usage.TotalTokens != 38 {
		t.Fatalf("requests=%d text=%q usage=%+v err=%v", requests.Load(), text, usage, err)
	}
	if id := <-started; id == "" || c.CancelSubtask(id) {
		t.Fatal("late cancellation replaced the deadline")
	}
	if r := savedSubtask(t, c); r.Status != "failed" || r.Reason != "child_deadline" {
		t.Fatalf("unexpected receipt: %+v", r)
	}
	totals, err := c.Session.UsageTotals()
	if err != nil || totals.Attempts != 3 || totals.UnreportedAttempts != 1 || totals.Usage.TotalTokens != 38 {
		t.Fatalf("stalled request accounting: %+v %v", totals, err)
	}
}

func TestDelegateCancellationRacingCompletion(t *testing.T) {
	c := subtaskConfig(t, nil)
	c.TraceRequests = true
	id := make(chan string, 1)
	completing := make(chan struct{})
	cancelled := make(chan bool, 1)
	c.OnEvent = func(e Event) {
		switch {
		case e.Kind == EventSubtaskStarted:
			id <- e.InvocationID
		case e.Kind == EventLLMRequest && e.Operation == "Subtask LLM call":
			// The provider has completed and the attempt is already billed.
			close(completing)
		}
	}
	go func() {
		select {
		case <-completing:
			cancelled <- c.CancelSubtask(<-id)
		case <-t.Context().Done():
		}
	}()
	_, bodies, err := runVerification(t, c, delegateSSE(), textSSE("child done"), textSSE("parent done"))
	if err != nil || len(bodies) != 3 || c.LastTerminalReason != TerminalEndTurn {
		t.Fatalf("requests=%d reason=%s err=%v", len(bodies), c.LastTerminalReason, err)
	}
	wantStatus, wantReason := "completed", "end_turn"
	if <-cancelled {
		wantStatus, wantReason = "cancelled", "abort"
	}
	if r := savedSubtask(t, c); r.Status != wantStatus || r.Reason != wantReason || !strings.Contains(bodies[2], wantReason) {
		t.Fatalf("cancellation winner was not delivered: %+v", r)
	}
	totals, err := c.Session.UsageTotals()
	if err != nil || totals.Attempts != 3 || totals.Usage.TotalTokens != 61 || c.LastTurnBudget.ReportedTokens != 61 {
		t.Fatalf("completed attempt lost or duplicated: %+v %v", totals, err)
	}
}
