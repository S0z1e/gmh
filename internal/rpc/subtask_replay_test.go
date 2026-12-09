package rpc

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/session"
	"minimalharness/internal/turnbudget"
)

func TestReplayDelegatedBudgetStopFromAnotherSession(t *testing.T) {
	const timeout = 15 * time.Second
	// Every reply costs 15 tokens. The first two child replies exceed its
	// share of the 55 remaining tokens, but leave room for the parent.
	writer, runner, root := setupTestApp(t, "suggest", []fakeStep{
		{kind: "tool", tool: "delegate", args: map[string]any{"task": "inspect the workspace", "context": ""}},
		{kind: "tool", tool: "git_status", args: map[string]any{}},
		{kind: "tool", tool: "read", args: map[string]any{"path": "t.txt"}},
		{kind: "text", text: "parent follow-up"},
	})
	limit := int64(70)
	writer.Cfg.TurnBudget = &turnbudget.Policy{MaxTokens: &limit}
	reader, err := app.Setup(app.Params{Root: root, SessionID: "observer", WorkspaceTrust: "trust"})
	if err != nil {
		t.Fatal(err)
	}
	owner := startDriver(t, writer, runner)
	view := startDriver(t, reader, &app.Runner{App: reader})
	// Closing input also releases a writer waiting for approval on a failing assertion.
	t.Cleanup(func() {
		for _, d := range []*driver{owner, view} {
			d.inW.Close()
			select {
			case err := <-d.done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(timeout):
				t.Error("RPC server did not shut down")
			}
			d.outR.Close()
		}
	})
	ready := owner.waitFor("ready", timeout)
	view.waitFor("ready", timeout)
	id, conn := ready["session"].(string), ready["connection_id"].(string)
	owner.send(map[string]any{"id": "run", "type": "prompt", "message": "Delegate the investigation"})
	owner.waitForResponse("run", timeout)
	start := owner.waitFor("subtask_started", timeout)
	invocation, _ := start["invocation_id"].(string)
	transcript, _ := start["output_file"].(string)
	if invocation == "" || transcript == "" {
		t.Fatalf("child start is missing its invocation or transcript: %v", start)
	}
	approval := owner.waitFor("approval_request", timeout)
	if approval["tool"] != "git_status" {
		t.Fatalf("unexpected approval: %v", approval)
	}

	// Discover the connection while the writer is waiting at the approval,
	// then use the same observer after the child appends its result.
	latest := func() float64 {
		t.Helper()
		page := view.query(t, "list", "list_connections", map[string]any{"session": id})
		rows := page["connections"].([]any)
		if len(rows) != 1 || page["replay_log"] != "ok" {
			t.Fatalf("discovery: %v", page)
		}
		row := rows[0].(map[string]any)
		if row["connection_id"] != conn || row["current"] != false {
			t.Fatalf("unexpected connection: %v", row)
		}
		return row["latest_sequence"].(float64)
	}
	cursor := latest()
	if cursor != approval["sequence"] {
		t.Fatalf("observer cursor %v, approval sequence %v", cursor, approval["sequence"])
	}
	owner.send(map[string]any{"id": "allow", "type": "approval_response", "approval_id": approval["id"], "approved": true})
	owner.waitForResponse("allow", timeout)
	settled := owner.waitFor("agent_settled", timeout)
	answer, _ := settled["text"].(string)
	if settled["reason"] != "end_turn" || strings.TrimSpace(answer) != "parent follow-up" {
		t.Fatalf("parent settlement: %v", settled)
	}
	if settled["metering"].(map[string]any)["attempts"] != float64(4) || settled["usage"].(map[string]any)["total"] != float64(60) {
		t.Fatalf("unexpected metering for four provider replies: %v", settled["metering"])
	}
	if got := latest(); got != settled["sequence"] {
		t.Fatalf("observer cursor %v after settlement at %v", got, settled["sequence"])
	}
	page := view.query(t, "replay", "replay", map[string]any{"resume_session": id, "connection_id": conn, "after_sequence": cursor})
	if page["stream_tail_may_be_missing"] != true || page["has_more"] != false || len(page["pending_approvals"].([]any)) != 0 {
		t.Fatalf("unexpected file-backed page: %v", page)
	}
	lastSequence := cursor
	var receipts, settlements int
	for _, raw := range page["events"].([]any) {
		event := raw.(map[string]any)
		seq, ok := event["sequence"].(float64)
		if !ok || seq <= lastSequence || event["connection_id"] != conn {
			t.Fatalf("unexpected replay event after sequence %v: %v", lastSequence, event)
		}
		lastSequence = seq
		if event["type"] == "agent_settled" {
			settlements++
			if receipts != 1 || seq != settled["sequence"] || event["turn_id"] != settled["turn_id"] ||
				event["reason"] != settled["reason"] || event["text"] != answer {
				t.Fatalf("observer settlement after %d delegate results: %v", receipts, event)
			}
		}
		if event["type"] != "tool_end" || event["tool"] != "delegate" {
			continue
		}
		receipts++
		var result session.SubtaskResult
		if err := json.Unmarshal([]byte(event["output"].(string)), &result); err != nil {
			t.Fatal(err)
		}
		if event["invocation_id"] != invocation || result.Transcript != transcript ||
			result.Status != "failed" || result.Reason != "child_token_limit" {
			t.Fatalf("replayed delegate result: %+v, event: %v", result, event)
		}
	}
	if receipts != 1 || settlements != 1 {
		t.Fatalf("observer recovered %d delegate results and %d settlements, want one of each", receipts, settlements)
	}
}
