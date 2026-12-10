package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
)

func TestRPCCancelDelegatedInvestigationAndResumeParent(t *testing.T) {
	for _, action := range []string{"cancel_subtask", "abort"} {
		t.Run(action, func(t *testing.T) {
			const timeout = 10 * time.Second
			a, runner, root := setupTestApp(t, "suggest", []fakeStep{
				{kind: "tool", tool: "delegate", args: map[string]any{"task": "inspect the workspace", "context": "start with t.txt"}},
				{kind: "tool", tool: "read", args: map[string]any{"path": "t.txt"}},
				{kind: "tool", tool: "git_status", args: map[string]any{}},
				{kind: "tool", tool: "write", args: map[string]any{"path": "follow-up", "content": "parent"}},
				{kind: "text", text: "Parent continued"},
			})
			id := a.Store.ID
			d := startDriver(t, a, runner)
			t.Cleanup(func() { _ = d.inW.Close() })
			d.waitFor("ready", timeout)
			d.send(map[string]any{"type": "prompt", "id": "p1", "message": "Investigate in a child"})
			d.waitForResponse("p1", timeout)
			start := d.waitFor("subtask_started", timeout)
			invocation, _ := start["invocation_id"].(string)
			ref, _ := start["output_file"].(string)
			if invocation == "" || ref == "" {
				t.Fatalf("missing child identity: %v", start)
			}
			// Wait at a real child approval boundary without racing a timer.
			req := d.waitFor("approval_request", timeout)
			if req["subtask_id"] != invocation || req["step_id"] == nil || req["step_id"] == start["step_id"] {
				t.Fatalf("approval belongs to the wrong child or step: start=%v request=%v", start, req)
			}
			if req["tool"] != "git_status" {
				t.Fatalf("child bypassed the parent approval policy: %v", req)
			}
			if stale := d.query(t, "stale", "cancel_subtask", map[string]any{"invocation_id": "previous"}); stale["cancelled"] != false {
				t.Fatalf("stale cancellation affected child: %v", stale)
			}
			response := d.query(t, "stop", action, map[string]any{"invocation_id": invocation})
			if response["cancelled"] != true && response["aborted"] != true {
				t.Fatalf("cancellation failed: %v", response)
			}
			end := d.waitFor("tool_end", timeout)
			output, _ := end["output"].(string)
			var report session.SubtaskResult
			if err := json.Unmarshal([]byte(output), &report); err != nil || report.Transcript != ref || report.Status != "cancelled" || report.Reason != "abort" || end["invocation_id"] != invocation {
				t.Fatalf("unexpected terminal result: %v err=%v", end, err)
			}
			checkChildApprovalReceipt(t, ref, invocation, req)
			if action == "cancel_subtask" {
				follow := d.waitFor("approval_request", timeout)
				if follow["tool"] != "write" || follow["id"] == req["id"] || follow["invocation_id"] == req["invocation_id"] {
					t.Fatalf("parent did not request fresh approval: %v", follow)
				}
				d.send(map[string]any{"id": "late", "type": "approval_response", "approval_id": req["id"], "approved": true})
				if late := waitForReply(d, "late", timeout); late["type"] != "error" {
					t.Fatalf("expired child approval accepted: %v", late)
				}
				d.query(t, "allow", "approval_response", map[string]any{"approval_id": follow["id"], "approved": true})
			}
			settled := d.waitFor("agent_settled", timeout)
			wantReason := "end_turn"
			wantCalls := 5
			if action == "abort" {
				wantReason, wantCalls = "abort", 3
			}
			if settled["reason"] != wantReason || action == "cancel_subtask" && !strings.Contains(settled["text"].(string), "Parent continued") {
				t.Fatalf("parent settlement = %v", settled)
			}
			content, readErr := os.ReadFile(filepath.Join(root, "follow-up"))
			if action == "abort" && !os.IsNotExist(readErr) || action == "cancel_subtask" && (readErr != nil || string(content) != "parent") {
				t.Fatalf("parent follow-up = %q, err = %v", content, readErr)
			}
			d.quit(t)
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := app.Setup(app.Params{Root: root, Resume: id})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			count := 0
			for _, m := range reopened.History {
				if m.Kind == session.SubtaskResultKind {
					count++
					if m.Content != output || m.InvocationID != invocation {
						t.Fatalf("resume changed child result: %+v", m)
					}
				}
				if strings.Contains(m.Content, "theta") {
					t.Fatal("child read escaped into parent history")
				}
			}
			totals, err := reopened.Store.UsageTotals()
			if err != nil || totals.Attempts != wantCalls || count != 1 {
				t.Fatalf("resume: child results=%d requests=%d want=%d err=%v", count, totals.Attempts, wantCalls, err)
			}
			transcript, err := os.ReadFile(ref)
			if err != nil || !strings.Contains(string(transcript), "theta") {
				t.Fatalf("missing cancelled child transcript: %v", err)
			}
		})
	}
}

func TestRPCChildContinuationIdentifiesItsModelStep(t *testing.T) {
	const timeout = 10 * time.Second
	read := fakeStep{kind: "tool", tool: "read", args: map[string]any{"path": "t.txt"}}
	a, runner, _ := setupTestApp(t, "auto", []fakeStep{
		{kind: "tool", tool: "delegate", args: map[string]any{"task": "inspect file", "context": ""}},
		read, read, {kind: "text", text: "parent done"},
	})
	a.Cfg.DoomLoopThreshold = 2
	d := startDriver(t, a, runner)
	t.Cleanup(func() { _ = d.inW.Close() })
	d.waitFor("ready", timeout)
	d.send(map[string]any{"id": "p", "type": "prompt", "message": "delegate the inspection"})
	d.waitForResponse("p", timeout)
	start := d.waitFor("subtask_started", timeout)
	dialog := d.waitFor("continuation_request", timeout)
	if dialog["subtask_id"] != start["invocation_id"] || dialog["step_id"] == nil || dialog["step_id"] == start["step_id"] {
		t.Fatalf("wrong child or step: start=%v dialog=%v", start, dialog)
	}
	// The second child model step requested the repeated read.
	var step map[string]any
	for range 2 {
		for {
			step = d.waitFor("step_usage", timeout)
			if step["subtask_id"] == start["invocation_id"] {
				break
			}
		}
	}
	if step["step_id"] != dialog["step_id"] {
		t.Fatalf("dialog=%v child step=%v", dialog, step)
	}
	d.query(t, "deny", "continuation_response", map[string]any{"continuation_id": dialog["id"], "decision": "deny"})
	d.waitFor("agent_settled", timeout)
	d.quit(t)
}

// Check the actual append count and IDs before replay repairs the tool batch.
func readSubtaskRecords[T any](t *testing.T, path string) []T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []T
	for line := range bytes.Lines(data) {
		var record T
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

// The provider reuses its tool_call_id across steps in this fixture.
func checkChildApprovalReceipt(t *testing.T, path, delegateID string, req map[string]any) tools.AuditEntry {
	t.Helper()
	store := &session.Store{Path: path}
	var entry tools.AuditEntry
	for _, record := range readSubtaskRecords[tools.AuditEntry](t, store.AuditPath()) {
		if record.Kind == tools.AuditKindApproval {
			if entry.Kind != "" {
				t.Fatal("duplicate approval receipt")
			}
			entry = record
		}
	}
	if entry.Kind != tools.AuditKindApproval || entry.Tool != tools.GitStatusTool || entry.ExitCode != -1 ||
		entry.InvocationID == "" || entry.InvocationID == delegateID || entry.InvocationID != req["invocation_id"] || entry.ToolCallID != req["tool_call_id"] {
		t.Fatalf("approval receipt = %+v, request = %v, delegate = %s", entry, req, delegateID)
	}
	count := 0
	for _, m := range readSubtaskRecords[llm.Message](t, path) {
		if m.Role == "tool" && m.InvocationID == entry.InvocationID {
			count++
			if m.Kind != "not_executed" || !m.ToolError || m.ToolCallID != entry.ToolCallID {
				t.Fatalf("unexpected protected read result: %+v", m)
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d protected read receipts, want one", count)
	}
	return entry
}

func TestRPCDisconnectDuringChildApproval(t *testing.T) {
	for _, tc := range []struct {
		name, detachCancel, childReason, parentReason string
		parentReads                                   int
		gatedFollowUp                                 bool
	}{
		{"detach", "0", "approval_detached", "end_turn", 1, false},
		{"parent needs approval", "0", "approval_detached", "abort", 1, true},
		{"cancel on detach", "1", "approval_detached", "abort", 0, false},
		{"stdin shutdown", "0", "abort", "abort", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const timeout = 10 * time.Second
			t.Setenv("HARNESS_RPC_DETACH_CANCEL", tc.detachCancel)
			t.Setenv("HARNESS_RPC_DETACH_GRACE_SECONDS", "0")
			read := fakeStep{kind: "tool", tool: "read", args: map[string]any{"path": "t.txt"}}
			follow := fakeStep{kind: "text", text: "Done"}
			if tc.gatedFollowUp {
				follow = fakeStep{kind: "tool", tool: "write", args: map[string]any{"path": "unapproved", "content": "blocked"}, additionalTools: []fakeStep{read}}
			}
			a, runner, root := setupTestApp(t, "suggest", []fakeStep{
				{kind: "tool", tool: "delegate", args: map[string]any{"task": "inspect Git status", "context": ""}, additionalTools: []fakeStep{read}},
				{kind: "tool", tool: "git_status", args: map[string]any{}},
				follow,
			})
			// git_status runs git in the workspace. Detect even a dispatch
			// whose output never made it to the transcript.
			bin := t.TempDir()
			name, script := "git", "#!/bin/sh\ntouch git-ran\nexit 1\n"
			if runtime.GOOS == "windows" {
				name, script = "git.cmd", "@echo off\ntype nul > git-ran\nexit /b 1\n"
			}
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			d := startDriver(t, a, runner)
			defer d.inW.Close()
			d.waitFor("ready", timeout)
			d.send(map[string]any{"id": "p", "type": "prompt", "message": "Delegate the inspection"})
			start := d.waitFor("subtask_started", timeout)
			req := d.waitFor("approval_request", timeout)
			if req["tool"] != tools.GitStatusTool {
				t.Fatalf("unexpected child approval: %v", req)
			}
			shutdown := tc.name == "stdin shutdown"
			if shutdown {
				d.inW.Close()
			} else {
				d.outR.Close()
				d.send(map[string]any{"type": "get_state"}) // force the next stdout write
			}
			select {
			case err := <-d.done:
				if shutdown && err != nil || !shutdown && !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("RPC exit: %v", err)
				}
			case <-time.After(timeout):
				t.Fatal("RPC did not settle after losing the client")
			}
			if got := string(a.Cfg.LastTerminalReason); got != tc.parentReason {
				t.Fatalf("parent reason = %q, want %q", got, tc.parentReason)
			}
			invocation, ref := start["invocation_id"].(string), start["output_file"].(string)
			var reports, reads int
			var writeID string
			var skipped []llm.Message
			for _, m := range readSubtaskRecords[llm.Message](t, a.Store.Path) {
				for _, inv := range m.ToolInvocations {
					if inv.ToolName == "write" {
						writeID = inv.ID
					}
				}
				if m.Role == "tool" && m.Kind == "not_executed" {
					skipped = append(skipped, m)
				}
				if m.Kind == session.SubtaskResultKind {
					reports++
					var r session.SubtaskResult
					if err := json.Unmarshal([]byte(m.Content), &r); err != nil || m.InvocationID != invocation || m.ToolCallID != start["tool_call_id"] ||
						r.Transcript != ref || r.Status != "cancelled" || r.Reason != tc.childReason {
						t.Fatalf("parent receipt = %+v, report = %+v, err = %v", m, r, err)
					}
				}
				if m.Role == "tool" && strings.Contains(m.Content, "theta") {
					reads++
					if m.InvocationID == "" || m.InvocationID == invocation || m.InvocationID == req["invocation_id"] {
						t.Fatalf("parent read has wrong invocation ID: %+v", m)
					}
				}
			}
			if reports != 1 || reads != tc.parentReads {
				t.Fatalf("child reports = %d, parent reads = %d", reports, reads)
			}
			if tc.gatedFollowUp {
				if writeID == "" || len(skipped) == 0 || skipped[0].InvocationID != writeID || skipped[0].ToolCallID != "call_mock1" || !skipped[0].ToolError {
					t.Fatalf("missing blocked write receipt for %q: %+v", writeID, skipped)
				}
				skipped = skipped[1:]
				if _, err := os.Stat(filepath.Join(root, "unapproved")); !os.IsNotExist(err) {
					t.Fatalf("parent write ran without approval: %v", err)
				}
			}
			if tc.parentReason == "abort" {
				if len(skipped) != 1 || skipped[0].InvocationID != "" || skipped[0].ToolCallID != "call_mock2" || !skipped[0].ToolError {
					t.Fatalf("unstarted sibling receipt = %+v", skipped)
				}
			} else if len(skipped) != 0 {
				t.Fatalf("unexpected skipped calls: %+v", skipped)
			}
			audit := checkChildApprovalReceipt(t, ref, invocation, req)
			if !shutdown && audit.OutcomeSource != tools.AuditSourceDetached {
				t.Fatalf("disconnected approval = %+v", audit)
			}
			if _, err := os.Stat(filepath.Join(root, "git-ran")); !os.IsNotExist(err) {
				t.Fatalf("blocked Git command ran: %v", err)
			}
		})
	}
}
