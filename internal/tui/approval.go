package tui

import (
	"context"
	"fmt"

	tea "charm.land/bubbletea/v2"

	"minimalharness/internal/agent"
	"minimalharness/internal/input"
)

// ApprovalRequest is one pending tool approval. The agent goroutine
// blocks on Reply; the model answers it from a y/n keypress. The agent
// never touches Bubble Tea directly — it only calls Approver.Ask.
type ApprovalRequest struct {
	ToolName  string
	Arguments string
	Prompt    string
	Reply     chan bool // buffered: the answer never blocks the UI
}

// ApprovalMsg carries a new approval request into the model.
type ApprovalMsg struct {
	Request *ApprovalRequest
}

type dismissApprovalMsg struct{ request *ApprovalRequest }

// Approver bridges the agent's Config.Ask to the TUI program.
type Approver struct {
	program *tea.Program
	dialogs input.PromptGate
}

func NewApprover(p *tea.Program) *Approver {
	return &Approver{program: p}
}

// Ask sends the request to the model and blocks until the user answers
// y or n. If the program is gone (quit while waiting), Reply stays
// unread and the process exits anyway — Ask never returns an error.
func (a *Approver) Ask(input agent.ApprovalRequest) (bool, error) {
	req := &ApprovalRequest{ToolName: input.ToolName, Arguments: input.Arguments, Prompt: input.Prompt(), Reply: make(chan bool, 1)}
	return a.askContext(input.Context, req)
}

func (a *Approver) ask(req *ApprovalRequest) (bool, error) {
	return a.askContext(context.Background(), req)
}

func (a *Approver) askContext(ctx context.Context, req *ApprovalRequest) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := a.dialogs.BeginPrompt(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	a.program.Send(ApprovalMsg{Request: req})
	select {
	case answer := <-req.Reply:
		return answer, nil
	case <-ctx.Done():
		a.program.Send(dismissApprovalMsg{req})
		return false, ctx.Err()
	}
}

// ConfirmSteal asks before /steal may signal another process. The caller must
// cancel ctx when the program stops, including a quit that never answered.
func (a *Approver) ConfirmSteal(ctx context.Context, id string) (bool, error) {
	return a.askContext(ctx, &ApprovalRequest{ToolName: "steal", Prompt: StealPrompt(id), Reply: make(chan bool, 1)})
}

// StealPrompt is the confirmation shown before a live owner may be signalled.
func StealPrompt(id string) string {
	return fmt.Sprintf("Steal session %s? This tries to end a stalled owner when its process identity is proven, and refuses when it is not. On Unix that is SIGTERM and then SIGKILL. The steal can fail if the lock is not released.", id)
}

// ConfirmContinuation is the TUI's doom-loop prompt, reusing the
// approval dialog: y continues once, n stops. The dialog is y/n
// only, so "always this session" is not offered here — the CLI and
// the RPC GUI offer all three decisions.
func (a *Approver) ConfirmContinuation(req agent.ContinuationRequest) (agent.ContinuationDecision, error) {
	prompt := fmt.Sprintf("Repeated tool call: %s %s was requested %d times with identical input. Continue once?", req.ToolName, req.InputPreview, req.RepeatCount)
	ok, err := a.askContext(req.Context, &ApprovalRequest{Prompt: prompt, Reply: make(chan bool, 1)})
	if err != nil {
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, err
	}
	if ok {
		return agent.ContinuationDecision{Outcome: agent.ContinuationOnce}, nil
	}
	return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, nil
}
