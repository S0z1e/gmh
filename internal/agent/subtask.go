package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/textutil"
	"minimalharness/internal/tools"
)

const maxSubtaskSteps = 8

var errSubtaskApprovalUnavailable = errors.New("subtask approval unavailable")

// The parent waits on the same goroutine. Only cancellation crosses threads.
type activeSubtask struct {
	mu     sync.Mutex
	id     string
	ctx    context.Context
	cancel context.CancelFunc
}

func (s *activeSubtask) start(parent context.Context, id string, deadline time.Time) (context.Context, context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithDeadline(parent, deadline)
	s.id, s.ctx, s.cancel = id, ctx, cancel
	return ctx, cancel
}

// Close cancellation before choosing the reason saved in the child transcript
// and parent receipt. The delegate still owns the context during settlement.
func (s *activeSubtask) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.id, s.ctx, s.cancel = "", nil, nil
}

// CancelSubtask cancels the matching foreground child and leaves the parent
// turn running. An ID from an earlier invocation cannot stop a later child.
func (c *Config) CancelSubtask(invocationID string) bool {
	s := &c.activeSubtask
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.id != invocationID || s.ctx == nil || s.ctx.Err() != nil {
		return false
	}
	s.cancel()
	return s.ctx.Err() == context.Canceled
}

func investigationPrompt(defs []llm.ToolDef) string {
	const scope = "Conduct a read-only investigation within the parent's workspace. Follow applicable project guidance and approval requirements. Return concise findings to the parent."
	if len(defs) == 0 {
		return scope + "\nNo tools are available. Answer from the supplied context."
	}
	names := make([]string, len(defs))
	for i, def := range defs {
		names[i] = def.Function.Name
	}
	return scope + "\nThe available tools are " + strings.Join(names, ", ") + "."
}

func (c *Config) investigation(store *session.Store) *Config {
	var defs []llm.ToolDef
	for _, def := range c.Tools {
		switch def.Function.Name {
		case "read", "grep", "glob", tools.GuidanceTool, tools.GitStatusTool:
			defs = append(defs, def)
		}
	}
	steps := maxSubtaskSteps
	if limit, limited := c.EffectiveMaxSteps(); limited {
		steps = min(steps, limit)
	}
	// Start with fresh read snapshots, jobs and output access. The workspace,
	// trust decision and policy hooks come from the already configured parent.
	exec := &tools.Executor{
		Root: c.Exec.Root, UntrustedWorkspace: c.Exec.UntrustedWorkspace, Guidance: c.Exec.Guidance,
		Plugins: c.Exec.Plugins, ImageInput: c.Exec.ImageInput, Sandbox: c.Exec.Sandbox,
	}
	return &Config{
		parent: c, Client: c.Client, Exec: exec, Tools: defs, Session: store,
		System:   investigationPrompt(defs),
		MaxSteps: steps, ContextLimit: c.ContextLimit, MaxLLMAttempts: c.MaxLLMAttempts,
		UsageRates: c.UsageRates, TraceRequests: c.TraceRequests,
		Headless: c.Headless, DenyInsteadOfPrompt: c.DenyInsteadOfPrompt, Ask: c.Ask,
		DoomLoopThreshold: c.DoomLoopThreshold, ConfirmContinuation: c.ConfirmContinuation,
		OnEvent: func(e Event) {
			switch e.Kind {
			case EventStepUsage, EventLLMRequest, EventApproval, EventApprovalReview:
				if c.OnEvent != nil {
					c.OnEvent(e)
				}
			}
		},
	}
}

// A delivered report is a successful tool invocation even when the child was
// cancelled or hit its own step limit. Storage failures stop the parent.
func (c *Config) delegate(ctx context.Context, inv llm.ToolInvocation, intent approvalIntent, total *llm.Usage) (res tools.ToolResult, persistErr, toolErr error) {
	if c.Session == nil || c.Exec == nil {
		return res, nil, errors.New("delegation requires a workspace and a parent session")
	}
	var args struct{ Task, Context string }
	if err := json.Unmarshal([]byte(inv.Arguments), &args); err != nil {
		return res, nil, err
	}
	store, err := c.Session.NewSubtask()
	if err != nil {
		err = fmt.Errorf("create subtask transcript: %w", err)
		return res, err, err
	}
	defer func() {
		if err := store.Close(); err != nil {
			persistErr = fmt.Errorf("close subtask transcript: %w", err)
		}
	}()
	history := []llm.Message{{Role: "user", Kind: "task", Content: args.Task}}
	if args.Context != "" {
		history = append(history, llm.Message{Role: "user", Kind: "subtask_context", Content: args.Context})
	}
	for _, m := range history {
		if err := store.Append(m); err != nil {
			return res, err, fmt.Errorf("save subtask input: %w", err)
		}
	}
	if err := c.Session.RecordSubtaskStart(inv, store.Path); err != nil {
		return res, err, fmt.Errorf("save subtask reference: %w", err)
	}
	child := c.investigation(store)
	deadline, _ := ctx.Deadline() // includes the caller's and the turn's deadline
	allowance := c.resources.tracker.ChildAllowance(time.Now(), deadline)
	childCtx, cancel := c.activeSubtask.start(ctx, inv.ID, allowance.Deadline())
	defer cancel()
	defer c.activeSubtask.finish()
	child.resources = &turnResources{turnMeter: c.resources.turnMeter, child: allowance, childCtx: childCtx}
	c.emit(Event{Kind: EventSubtaskStarted, ToolName: inv.ToolName, ToolCallID: inv.ToolCallID, InvocationID: inv.ID, ToolOutputFile: store.Path})
	answer, usage, runErr := child.runTask(childCtx, history, intent)
	c.addObservedUsage(total, usage)

	report := session.SubtaskResult{InvocationID: inv.ID, Status: "completed", Transcript: store.Path, Reason: string(child.LastTerminalReason)}
	switch {
	case errors.Is(runErr, ErrApprovalDetached):
		report.Status, report.Reason = "cancelled", "approval_detached"
	case child.LastTerminalReason == TerminalAbort:
		report.Status, report.Reason = "cancelled", string(TerminalAbort)
	case errors.Is(runErr, errSubtaskApprovalUnavailable):
		report.Status, report.Reason = "cancelled", "approval_unavailable"
	case runErr != nil:
		report.Status = "failed"
		if answer == "" && runErr != nil {
			answer = runErr.Error()
		}
	}
	if c.Exec.Plugins != nil {
		answer = c.Exec.Plugins.RunToolResultHooks(ctx, inv.ToolName, inv.Arguments, answer, runErr)
	}
	answer = strings.ToValidUTF8(answer, "\uFFFD")
	report.Result = textutil.Prefix(answer, session.MaxSubtaskResultBytes)
	report.Truncated = len(report.Result) < len(answer)
	if err := store.FinalizeSubtask(report); err != nil {
		// Leave the start outstanding so reopen can settle it from durable evidence.
		err = fmt.Errorf("finalize subtask: %w", err)
		c.noteStorageErr(err)
		return tools.ToolResult{OutputFile: store.Path}, err, err
	}
	return tools.ToolResult{Text: report.Text(), OutputFile: store.Path, Truncated: report.Truncated}, child.persistErr, nil
}
