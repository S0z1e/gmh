package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/plugins"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
)

const maxSubtaskSteps = 8

var errSubtaskApprovalUnavailable = errors.New("subtask approval unavailable")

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

func investigationTools(offered []llm.ToolDef) []llm.ToolDef {
	var defs []llm.ToolDef
	for _, def := range offered {
		switch def.Function.Name {
		case "read", "grep", "glob", tools.GuidanceTool, tools.GitStatusTool:
			defs = append(defs, def)
		}
	}
	return defs
}

func (c *Config) investigationSpec(store *session.Store, inv llm.ToolInvocation, history []llm.Message, intent approvalIntent) (*investigationSpec, error) {
	steps := maxSubtaskSteps
	if limit, limited := c.EffectiveMaxSteps(); limited {
		steps = min(steps, limit)
	}
	s := &investigationSpec{
		Family: c.Session.OutputID(), TranscriptID: store.ID, Root: c.Exec.Root,
		Sandbox: c.Exec.Sandbox, Untrusted: c.Exec.UntrustedWorkspace, ImageInput: c.Exec.ImageInput,
		Client: c.Client, Tools: investigationTools(c.Tools), History: history, Invocation: inv, Intent: intent,
		MaxSteps: steps, ContextLimit: c.ContextLimit, Attempts: c.MaxLLMAttempts,
		Trace: c.TraceRequests, Strict: c.invalidUsageStopsTurn(),
		Headless: c.Headless, Deny: c.DenyInsteadOfPrompt, Doom: c.DoomLoopThreshold,
		HasContinuation: c.ConfirmContinuation != nil,
	}
	if c.Exec.Guidance != nil {
		s.GuidanceID = c.Exec.Guidance.FileID()
	}
	if c.Client == nil {
		return nil, errors.New("investigation requires a configured provider")
	}
	if h := c.Client.HTTP; h != nil {
		s.HTTPTimeout = &h.Timeout
	}
	if c.Exec.Plugins != nil {
		reg, ok := c.Exec.Plugins.(*plugins.Registry)
		if !ok {
			return nil, errors.New("cannot isolate the configured in-process plugin runner")
		}
		hooks, err := reg.InvestigationHooks()
		if err != nil {
			return nil, err
		}
		s.Hooks = hooks
		if s.Untrusted && len(hooks.Programs) != 0 {
			return nil, errors.New("cannot activate workspace plugins in an untrusted investigation")
		}
	}
	return s, nil
}

// A prepared background investigation starts only after the parent has committed
// the launch acknowledgement. Foreground callers still wait for the report.
type delegation struct {
	parent  *Config
	store   *session.Store
	spec    *investigationSpec
	specErr error
	model   *Config
	budget  *turnResources
	posts   chan struct{}
	inv     llm.ToolInvocation
	ctx     context.Context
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
	// investigationModel applies only to a foreground call. A background child
	// keeps the parent model, even when the setting is missing or unusable.
	choice := investigationChoice{inherit: true}
	if !args.Background {
		var resolveErr error
		choice, resolveErr = c.resolveInvestigation()
		if resolveErr != nil || choice.reason != "" {
			res, stop, toolErr := c.finishUnavailable(ctx, store, inv, choice, resolveErr)
			return res, nil, stop, toolErr
		}
	}
	spec, specErr := c.investigationSpec(store, inv, history, intent)
	model := c
	if spec != nil {
		model = applyInvestigation(spec, c, choice)
	}
	d := &delegation{parent: c, store: store, ctx: ctx, inv: inv, spec: spec, specErr: specErr, model: model}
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
	if d.spec != nil && d.spec.HTTPTimeout != nil {
		d.posts = d.parent.providerRelays.slots(background)
	}
	meter := d.parent.resources.turnMeter
	deadline, _ := d.ctx.Deadline()
	meter.mu.Lock()
	claim := meter.tracker.ChildAllowance(time.Now(), deadline, background)
	meter.mu.Unlock()
	d.ctx = d.parent.activeSubtasks.start(d.ctx, SubtaskStatus{InvocationID: inv.ID, ToolCallID: inv.ToolCallID,
		Transcript: d.store.Path, Background: background}, claim.Deadline())
	d.budget = &turnResources{turnMeter: meter, child: claim, childCtx: d.ctx}
	d.parent.emit(Event{Kind: EventSubtaskStarted, ToolName: inv.ToolName, ToolCallID: inv.ToolCallID,
		InvocationID: inv.ID, ToolOutputFile: d.store.Path, Background: background})
}

func (d *delegation) run() subtaskCompletion {
	inv, budget := d.inv, d.budget
	defer func() {
		budget.mu.Lock()
		budget.child.Release()
		budget.wakeLocked()
		budget.mu.Unlock()
	}()
	model := d.model
	if model == nil {
		model = d.parent
	}
	host := investigationHost{parent: d.parent, model: model, posts: d.posts, accounting: Config{Session: d.parent.Session, resources: budget}}
	var result investigationResult
	if d.specErr != nil {
		result = failedInvestigation("error", d.specErr)
	} else {
		result = host.run(d.ctx, d.spec)
	}
	cancelErr := d.parent.activeSubtasks.finish(inv.ID)
	report := result.Report
	report.InvocationID, report.Transcript = inv.ID, d.store.Path
	switch {
	case report.Reason == "forced_stop", report.Reason == "approval_detached":
	case errors.Is(cancelErr, context.Canceled):
		report.Status, report.Reason = "cancelled", string(TerminalAbort)
	case errors.Is(cancelErr, context.DeadlineExceeded):
		report.Status, report.Reason = "failed", "child_deadline"
	}
	stopParent := host.accounting.persistErr
	if result.StorageError != "" {
		stopParent = errors.Join(stopParent, errors.New(result.StorageError))
	}
	finalErr := d.store.FinalizeSubtask(report)
	if finalErr != nil {
		stopParent = errors.Join(stopParent, fmt.Errorf("finalize subtask: %w", finalErr))
	}
	if err := d.store.Close(); err != nil {
		stopParent = errors.Join(stopParent, fmt.Errorf("close subtask transcript: %w", err))
	}
	return subtaskCompletion{callID: inv.ToolCallID, report: report, finalized: finalErr == nil, usage: host.spent, err: stopParent}
}
