package rpc

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/session"
)

func TestRPCCancelDelegatedInvestigationAndResumeParent(t *testing.T) {
	for _, action := range []string{"cancel_subtask", "abort"} {
		t.Run(action, func(t *testing.T) {
			const timeout = 10 * time.Second
			a, runner, root := setupTestApp(t, "suggest", []fakeStep{
				{kind: "tool", tool: "delegate", args: map[string]any{"task": "inspect the workspace", "context": "start with t.txt"}},
				{kind: "tool", tool: "read", args: map[string]any{"path": "t.txt"}},
				{kind: "tool", tool: "git_status", args: map[string]any{}},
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
			if req := d.waitFor("approval_request", timeout); req["tool"] != "git_status" {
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
			if err := json.Unmarshal([]byte(output), &report); err != nil || report.Transcript != ref || report.Status != "cancelled" || end["invocation_id"] != invocation {
				t.Fatalf("unexpected terminal result: %v err=%v", end, err)
			}
			settled := d.waitFor("agent_settled", timeout)
			wantReason := "end_turn"
			wantCalls := 4
			if action == "abort" {
				wantReason, wantCalls = "abort", 3
			}
			if settled["reason"] != wantReason || action == "cancel_subtask" && !strings.Contains(settled["text"].(string), "Parent continued") {
				t.Fatalf("parent settlement = %v", settled)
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
