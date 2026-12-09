package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"minimalharness/internal/tools"
)

func TestPersistedBashExecutionAudit(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		background    bool
		cancel        bool
		timeout       int
		exitCode      int
	}{
		{name: "foreground timeout", command: "sleep 30", timeout: 1, exitCode: -1},
		{name: "background timeout", command: "sleep 30", background: true, timeout: 1, exitCode: -1},
		{name: "nonzero exit", command: "echo 'bash timed out after 1s' >&2; exit 124", exitCode: 124},
		{name: "user cancellation", command: "sleep 30", background: true, cancel: true, exitCode: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := setupWithPlan(t)
			defer a.Close()
			exec := a.Cfg.Exec
			ctx := tools.WithInvocation(t.Context(), "inv-1", "call-1")
			args := tools.BashArgs{Command: tc.command, Background: tc.background, Timeout: tc.timeout}
			var runErr error
			if tc.background {
				job, err := exec.BashBackground(ctx, args)
				if err != nil {
					t.Fatal(err)
				}
				if tc.cancel {
					job.Cancel()
				}
				select {
				case <-job.Done():
				case <-time.After(10 * time.Second):
					t.Fatal("job did not finish")
				}
				result, _ := job.Result()
				runErr = result.Err
			} else {
				_, runErr = exec.Bash(ctx, args)
			}
			if runErr == nil || tools.IsTimeout(runErr) != (tc.timeout != 0) || errors.Is(runErr, context.Canceled) != tc.cancel {
				t.Fatalf("unexpected execution result: %v", runErr)
			}

			raw, err := os.ReadFile(a.Store.AuditPath())
			if err != nil {
				t.Fatal(err)
			}
			var row tools.AuditEntry
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatalf("expected one audit row: %v (%s)", err, raw)
			}
			want := tools.AuditClassification{Kind: tools.AuditKindBash, InvocationID: "inv-1", ToolCallID: "call-1"}
			if tc.timeout != 0 {
				want.Disposition, want.OutcomeSource = tools.AuditDispositionTimedOut, tools.AuditSourceTimeout
			}
			if row.Disposition != want.Disposition || row.OutcomeSource != want.OutcomeSource || row.Classify() != want {
				t.Fatalf("audit row %s classified as %+v, want %+v", raw, row.Classify(), want)
			}
			if row.Tool != "bash" || row.Args != tc.command || row.ExitCode != tc.exitCode || row.Error != runErr.Error() || row.Decision != "" || row.Approver != "" {
				t.Fatalf("unexpected execution audit row: %s", raw)
			}
		})
	}
}
