package tools

import "time"

// Audit kind constants identify the category of an AuditEntry record.
const (
	AuditKindApproval     = "approval"
	AuditKindContinuation = "continuation"
	AuditKindBash         = "bash"
	AuditKindDenied       = "denied"
)

// Audit disposition constants classify structured audit outcomes.
const (
	AuditDispositionApproved = "approved"
	AuditDispositionDenied   = "denied"
	AuditDispositionTimedOut = "timed_out"
	AuditDispositionErrored  = "errored"
)

// Audit outcome source constants identify what produced an audit outcome.
const (
	AuditSourceUser          = "user"
	AuditSourceReviewer      = "reviewer"
	AuditSourcePolicy        = "policy"
	AuditSourcePlugin        = "plugin"
	AuditSourceProgressGuard = "progress_guard"
	AuditSourceDenylist      = "denylist"
	AuditSourceTimeout       = "timeout"
	AuditSourceDetached      = "detached"
	AuditSourceCancelled     = "cancelled"
)

// AuditEntry is one auditable event: an approval decision, a continuation
// decision, a bash execution, or a denylist/policy denial. The caller
// (app.Setup) wires Executor.Audit to the session store's sidecar file; audit
// failures must never break the loop, so writers ignore them.
//
// ExitCode is -1 when the tool did not run (denied, timed out, or errored) or
// did not exit (timed out); otherwise it is the process exit code (0 = success).
type AuditEntry struct {
	TS            time.Time `json:"ts"`
	Kind          string    `json:"kind"` // "approval", "continuation", "bash", "denied"
	Tool          string    `json:"tool"`
	Args          string    `json:"args,omitempty"`
	Decision      string    `json:"decision,omitempty"`       // "approved" | "denied" | "timed_out"
	Disposition   string    `json:"disposition,omitempty"`    // "approved" | "denied" | "timed_out" | "errored"
	OutcomeSource string    `json:"outcome_source,omitempty"` // "user" | "reviewer" | "policy" | "timeout" | "detached" | "cancelled" | "plugin" | "progress_guard" | "denylist"
	Approver      string    `json:"approver,omitempty"`
	Reason        string    `json:"reason,omitempty"`
	ExitCode      int       `json:"exit_code"`
	Error         string    `json:"error,omitempty"`

	ToolCallID   string `json:"tool_call_id,omitempty"`
	InvocationID string `json:"invocation_id,omitempty"`
}

func bashExecutionAudit(command string, exitCode int, err error) AuditEntry {
	entry := AuditEntry{Kind: AuditKindBash, Tool: "bash", Args: truncate(command, 500), ExitCode: exitCode}
	if err != nil {
		entry.Error = err.Error()
		if IsTimeout(err) {
			entry.Disposition = AuditDispositionTimedOut
			entry.OutcomeSource = AuditSourceTimeout
		}
	}
	return entry
}

// AuditClassification is the normalized classification of an AuditEntry,
// providing read compatibility for legacy audit records written before
// disposition, outcome_source, and kind:"continuation" were emitted.
type AuditClassification struct {
	Kind          string
	Disposition   string
	OutcomeSource string
	ToolCallID    string
	InvocationID  string
}

// Classify normalizes current and legacy AuditEntry records into a structured
// kind, disposition, and outcome source without parsing free-form error text,
// while preserving ToolCallID and InvocationID for correlation.
func (e AuditEntry) Classify() AuditClassification {
	c := AuditClassification{
		Kind:          e.Kind,
		Disposition:   e.Disposition,
		OutcomeSource: e.OutcomeSource,
		ToolCallID:    e.ToolCallID,
		InvocationID:  e.InvocationID,
	}

	// Legacy approval and continuation timeouts recorded Decision: "denied" with
	// structured Approver: "timeout" (and Kind: "denied" for continuation).
	if e.Approver == AuditSourceTimeout {
		if c.Kind == AuditKindDenied {
			c.Kind = AuditKindContinuation
		}
		if c.Disposition == "" || c.Disposition == AuditDispositionDenied {
			c.Disposition = AuditDispositionTimedOut
		}
		if c.OutcomeSource == "" {
			c.OutcomeSource = AuditSourceTimeout
		}
		return c
	}

	if c.Disposition == "" {
		switch e.Decision {
		case AuditDispositionApproved:
			c.Disposition = AuditDispositionApproved
		case AuditDispositionTimedOut:
			c.Disposition = AuditDispositionTimedOut
		case AuditDispositionDenied:
			c.Disposition = AuditDispositionDenied
		default:
			switch {
			case e.Kind == AuditKindDenied:
				c.Disposition = AuditDispositionDenied
			case e.Kind == AuditKindApproval && e.Error != "":
				c.Disposition = AuditDispositionErrored
			}
		}
	}

	if c.OutcomeSource == "" {
		switch {
		case e.Approver != "":
			c.OutcomeSource = e.Approver
		case c.Disposition == AuditDispositionTimedOut:
			c.OutcomeSource = AuditSourceTimeout
		}
	}

	return c
}
