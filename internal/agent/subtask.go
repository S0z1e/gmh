package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/textutil"
	"minimalharness/internal/tools"
)

const maxSubtaskSteps = 8

var errSubtaskApprovalUnavailable = errors.New("subtask approval unavailable")

func (c *Config) investigation(store *session.Store, id string) *Config {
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
		System:   c.System + "\nInvestigate the delegated task using the available read-only tools. Return a concise finding to the parent.",
		MaxSteps: steps, ContextLimit: c.ContextLimit, MaxLLMAttempts: c.MaxLLMAttempts,
		UsageRates: c.UsageRates, TraceRequests: c.TraceRequests,
		Headless: c.Headless, DenyInsteadOfPrompt: c.DenyInsteadOfPrompt, Ask: c.Ask,
		DoomLoopThreshold: c.DoomLoopThreshold, ConfirmContinuation: c.ConfirmContinuation,
		OnEvent: func(e Event) {
			switch e.Kind {
			case EventStepUsage, EventLLMRequest, EventApproval, EventApprovalReview:
				e.SubtaskID = id
				c.publishEvent(e)
			}
		},
	}
}

// A prepared background investigation starts only after the parent has committed
// the launch acknowledgement. Foreground callers still wait for the report.
type delegation struct {
	parent  *Config
	child   *Config
	inv     llm.ToolInvocation
	ctx     context.Context
	intent  approvalIntent
	history []llm.Message
}

func (c *Config) delegate(ctx context.Context, inv llm.ToolInvocation, intent approvalIntent, total *llm.Usage) (res tools.ToolResult, background *delegation, stopParent, toolErr error) {
	if c.Session == nil || c.Exec == nil {
		return res, nil, nil, errors.New("delegation requires a workspace and a parent session")
	}
	var args struct {
		Task, Context string
		Background    bool
	}
	if err := json.Unmarshal([]byte(inv.Arguments), &args); err != nil {
		return res, nil, nil, err
	}
	if args.Background && c.background != nil && c.background.pending >= maxBackgroundSubtasks {
		return res, nil, nil, fmt.Errorf("all %d background investigation slots are occupied", maxBackgroundSubtasks)
	}
	store, err := c.Session.NewSubtask()
	if err != nil {
		err = fmt.Errorf("create subtask transcript: %w", err)
		return res, nil, err, err
	}
	history := []llm.Message{{Role: "user", Kind: "task", Content: args.Task}}
	if args.Context != "" {
		history = append(history, llm.Message{Role: "user", Kind: "subtask_context", Content: args.Context})
	}
	for _, m := range history {
		if err := store.Append(m); err != nil {
			return res, nil, errors.Join(err, store.Close()), fmt.Errorf("save subtask input: %w", err)
		}
	}
	d := &delegation{parent: c, child: c.investigation(store, inv.ID), ctx: ctx, inv: inv, history: history, intent: intent}
	if args.Background {
		report := session.SubtaskResult{Status: "running", InvocationID: inv.ID, Transcript: store.Path}
		return tools.ToolResult{Status: tools.ResultBackground, Text: report.Text(), OutputFile: store.Path}, d, nil, nil
	}
	if err := c.Session.RecordSubtaskStart(inv, store.Path); err != nil {
		return res, nil, errors.Join(err, store.Close()), fmt.Errorf("save subtask reference: %w", err)
	}
	d.start(false)
	done := d.run()
	c.activeSubtasks.remove(inv.ID)
	c.addObservedUsage(total, done.usage)
	report := done.report
	if !done.finalized {
		c.noteStorageErr(done.err)
		return tools.ToolResult{OutputFile: report.Transcript}, nil, done.err, done.err
	}
	return tools.ToolResult{Text: report.Text(), OutputFile: report.Transcript, Truncated: report.Truncated}, nil, done.err, nil
}

func (d *delegation) start(background bool) {
	inv := d.inv
	meter := d.parent.resources.turnMeter
	deadline, _ := d.ctx.Deadline()
	meter.mu.Lock()
	claim := meter.tracker.ChildAllowance(time.Now(), deadline, background)
	meter.mu.Unlock()
	d.ctx = d.parent.activeSubtasks.start(d.ctx, SubtaskStatus{InvocationID: inv.ID, ToolCallID: inv.ToolCallID,
		Transcript: d.child.Session.Path, Background: background}, claim.Deadline())
	d.child.resources = &turnResources{turnMeter: meter, child: claim, childCtx: d.ctx}
	d.parent.emit(Event{Kind: EventSubtaskStarted, ToolName: inv.ToolName, ToolCallID: inv.ToolCallID,
		InvocationID: inv.ID, ToolOutputFile: d.child.Session.Path, Background: background})
}

func (d *delegation) run() subtaskCompletion {
	child, inv := d.child, d.inv
	budget := child.resources
	defer func() {
		budget.mu.Lock()
		budget.child.Release()
		budget.wakeLocked()
		budget.mu.Unlock()
	}()
	answer, usage, runErr := child.runTask(d.ctx, d.history, d.intent)
	if child.Exec.Plugins != nil {
		answer = child.Exec.Plugins.RunToolResultHooks(d.ctx, inv.ToolName, inv.Arguments, answer, runErr)
	}
	cancelErr := d.parent.activeSubtasks.finish(inv.ID)
	report := session.SubtaskResult{InvocationID: inv.ID, Status: "completed", Transcript: child.Session.Path, Reason: string(child.LastTerminalReason)}
	switch {
	case errors.Is(runErr, ErrApprovalDetached):
		report.Status, report.Reason = "cancelled", "approval_detached"
	case errors.Is(cancelErr, context.Canceled):
		report.Status, report.Reason = "cancelled", string(TerminalAbort)
	case errors.Is(runErr, errSubtaskApprovalUnavailable):
		report.Status, report.Reason = "cancelled", "approval_unavailable"
	case runErr != nil || cancelErr != nil:
		report.Status = "failed"
		if answer == "" && runErr != nil {
			answer = runErr.Error()
		}
	}
	answer = strings.ToValidUTF8(answer, "\uFFFD")
	report.Result = textutil.Prefix(answer, session.MaxSubtaskResultBytes)
	report.Truncated = len(report.Result) < len(answer)
	stopParent := child.persistErr
	finalErr := child.Session.FinalizeSubtask(report)
	if finalErr != nil {
		stopParent = errors.Join(stopParent, fmt.Errorf("finalize subtask: %w", finalErr))
	}
	if err := child.Session.Close(); err != nil {
		stopParent = errors.Join(stopParent, fmt.Errorf("close subtask transcript: %w", err))
	}
	return subtaskCompletion{callID: inv.ToolCallID, report: report, finalized: finalErr == nil, usage: usage, err: stopParent}
}
