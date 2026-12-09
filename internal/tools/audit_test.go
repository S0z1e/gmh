package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// Bash audits every execution with its exit code, and audits denylist
// denials instead of running.
func TestBashAudit(t *testing.T) {
	root := t.TempDir()
	var entries []AuditEntry
	e := &Executor{Root: root, Audit: func(en AuditEntry) { entries = append(entries, en) }}

	if _, err := e.Bash(context.Background(), BashArgs{Command: "echo ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Bash(context.Background(), BashArgs{Command: "exit 3"}); err == nil {
		t.Fatal("exit 3 should error")
	}
	if _, err := e.Bash(context.Background(), BashArgs{Command: "rm -rf /"}); err == nil {
		t.Fatal("denylisted command should error")
	}
	if len(entries) != 3 {
		t.Fatalf("got %d audit entries, want 3", len(entries))
	}
	if entries[0].Kind != AuditKindBash || entries[0].ExitCode != 0 {
		t.Fatalf("success entry = %+v", entries[0])
	}
	if entries[1].Kind != AuditKindBash || entries[1].ExitCode != 3 {
		t.Fatalf("failure entry = %+v", entries[1])
	}
	if entries[2].Kind != AuditKindDenied || entries[2].Disposition != AuditDispositionDenied || entries[2].OutcomeSource != AuditSourceDenylist || entries[2].ExitCode != -1 || entries[2].Error == "" {
		t.Fatalf("denial entry = %+v", entries[2])
	}
	if entries[2].Args != "rm -rf /" {
		t.Fatalf("denial args = %q", entries[2].Args)
	}
}

// The per-call timeout is honoured and audited as a timeout.
func TestBashTimeoutAudit(t *testing.T) {
	root := t.TempDir()
	var entries []AuditEntry
	e := &Executor{Root: root, Audit: func(en AuditEntry) { entries = append(entries, en) }}
	if _, err := e.Bash(context.Background(), BashArgs{Command: "sleep 5", Timeout: 1}); err == nil {
		t.Fatal("sleep past timeout should error")
	}
	if len(entries) != 1 || entries[0].ExitCode != -1 {
		t.Fatalf("timeout entry = %+v", entries)
	}
}

func TestBashExecutionAuditRequiresTypedTimeout(t *testing.T) {
	err := errors.New("bash timed out after 1s")
	entry := bashExecutionAudit("sleep 5", -1, err)
	if entry.Error != err.Error() || entry.Disposition != "" || entry.OutcomeSource != "" {
		t.Fatalf("untyped error classified as a timeout: %+v", entry)
	}
}

func TestAuditEntryClassifyCompatibility(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want AuditClassification
	}{
		{
			name: "legacy bash timeout diagnostic without structured evidence",
			raw:  `{"kind":"bash","tool":"bash","exit_code":-1,"error":"bash timed out after 1s","tool_call_id":"call_1","invocation_id":"inv_1"}`,
			want: AuditClassification{Kind: AuditKindBash, ToolCallID: "call_1", InvocationID: "inv_1"},
		},
		{
			name: "current approval timeout",
			raw:  `{"kind":"approval","tool":"write","decision":"timed_out","disposition":"timed_out","outcome_source":"timeout","approver":"timeout","reason":"Approval request timed out before a response arrived.","exit_code":-1,"error":"approval timed out: approval request appr-1 after 30ms","tool_call_id":"call_1","invocation_id":"inv_1"}`,
			want: AuditClassification{Kind: AuditKindApproval, Disposition: AuditDispositionTimedOut, OutcomeSource: AuditSourceTimeout, ToolCallID: "call_1", InvocationID: "inv_1"},
		},
		{
			name: "current continuation timeout",
			raw:  `{"kind":"continuation","tool":"read","decision":"timed_out","disposition":"timed_out","outcome_source":"timeout","approver":"timeout","reason":"continuation prompt timed out","exit_code":-1,"error":"approval timed out: continuation request cont-1 after 30ms","tool_call_id":"call_2","invocation_id":"inv_2"}`,
			want: AuditClassification{Kind: AuditKindContinuation, Disposition: AuditDispositionTimedOut, OutcomeSource: AuditSourceTimeout, ToolCallID: "call_2", InvocationID: "inv_2"},
		},
		{
			name: "current explicit user denial",
			raw:  `{"kind":"approval","tool":"write","decision":"denied","disposition":"denied","outcome_source":"user","approver":"user","exit_code":-1,"tool_call_id":"call_3","invocation_id":"inv_3"}`,
			want: AuditClassification{Kind: AuditKindApproval, Disposition: AuditDispositionDenied, OutcomeSource: AuditSourceUser, ToolCallID: "call_3", InvocationID: "inv_3"},
		},
		{
			name: "legacy approval timeout",
			raw:  `{"kind":"approval","tool":"write","decision":"denied","approver":"timeout","reason":"Approval request timed out before a response arrived.","exit_code":-1,"tool_call_id":"call_4","invocation_id":"inv_4"}`,
			want: AuditClassification{Kind: AuditKindApproval, Disposition: AuditDispositionTimedOut, OutcomeSource: AuditSourceTimeout, ToolCallID: "call_4", InvocationID: "inv_4"},
		},
		{
			name: "legacy continuation timeout",
			raw:  `{"kind":"denied","tool":"read","decision":"denied","approver":"timeout","reason":"continuation prompt timed out","exit_code":-1,"error":"approval timed out: continuation request cont-9 after 300s","tool_call_id":"call_5","invocation_id":"inv_5"}`,
			want: AuditClassification{Kind: AuditKindContinuation, Disposition: AuditDispositionTimedOut, OutcomeSource: AuditSourceTimeout, ToolCallID: "call_5", InvocationID: "inv_5"},
		},
		{
			name: "legacy approval user denial",
			raw:  `{"kind":"approval","tool":"write","decision":"denied","approver":"user","exit_code":-1,"tool_call_id":"call_6","invocation_id":"inv_6"}`,
			want: AuditClassification{Kind: AuditKindApproval, Disposition: AuditDispositionDenied, OutcomeSource: AuditSourceUser, ToolCallID: "call_6", InvocationID: "inv_6"},
		},
		{
			name: "legacy approval user approval",
			raw:  `{"kind":"approval","tool":"write","decision":"approved","approver":"user","exit_code":-1,"tool_call_id":"call_7","invocation_id":"inv_7"}`,
			want: AuditClassification{Kind: AuditKindApproval, Disposition: AuditDispositionApproved, OutcomeSource: AuditSourceUser, ToolCallID: "call_7", InvocationID: "inv_7"},
		},
		{
			name: "legacy approval errored",
			raw:  `{"kind":"approval","tool":"write","exit_code":-1,"error":"approval cancelled: rpc client detached","tool_call_id":"call_8","invocation_id":"inv_8"}`,
			want: AuditClassification{Kind: AuditKindApproval, Disposition: AuditDispositionErrored, OutcomeSource: "", ToolCallID: "call_8", InvocationID: "inv_8"},
		},
		{
			name: "legacy policy denial without approver",
			raw:  `{"kind":"denied","tool":"read","decision":"denied","exit_code":-1,"error":"repeated tool call denied","tool_call_id":"call_9","invocation_id":"inv_9"}`,
			want: AuditClassification{Kind: AuditKindDenied, Disposition: AuditDispositionDenied, OutcomeSource: "", ToolCallID: "call_9", InvocationID: "inv_9"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var entry AuditEntry
			if err := json.Unmarshal([]byte(tc.raw), &entry); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			got := entry.Classify()
			if got != tc.want {
				t.Fatalf("Classify() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
