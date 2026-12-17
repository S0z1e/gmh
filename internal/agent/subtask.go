package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"nook/internal/llm"
	"nook/internal/plugins"
	"nook/internal/session"
	"nook/internal/tools"
)

const (
	maxSubtaskSteps         = 8
	maxWritableSubtaskSteps = 20
	subtaskTimeout          = 5 * time.Minute
)

var errSubtaskApprovalUnavailable = errors.New("subtask approval unavailable")

func formatSubtaskPrompt(scope string, defs []llm.ToolDef) string {
	if len(defs) == 0 {
		return scope + "\nNo tools are available. Answer from the supplied context."
	}
	names := make([]string, len(defs))
	for i, def := range defs {
		names[i] = def.Function.Name
	}
	return scope + "\nThe available tools are " + strings.Join(names, ", ") + "."
}

func investigationPrompt(defs []llm.ToolDef) string {
	return formatSubtaskPrompt("Conduct a read-only investigation within the parent's workspace. Follow applicable project guidance and approval requirements. Return concise findings to the parent.", defs)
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

func writableSubtaskPrompt(defs []llm.ToolDef) string {
	return formatSubtaskPrompt("Complete the delegated coding task inside an isolated temporary git worktree. You may read, write, edit files, and run shell commands to verify your changes. The parent working tree is untouched; changed files and diff are summarized back to the parent automatically. Return a concise summary of what you changed and verified.", defs)
}

func writableSubtaskTools(offered []llm.ToolDef) []llm.ToolDef {
	var defs []llm.ToolDef
	for _, def := range offered {
		switch def.Function.Name {
		case "read", "write", "edit", "apply_patch", "bash", "grep", "glob", "lsp", "memory", tools.GuidanceTool, tools.GitStatusTool:
			defs = append(defs, def)
		}
	}
	return defs
}

func subtaskCacheKey(parentKey, childID string) string {
	parentKey = strings.TrimSpace(parentKey)
	childID = strings.TrimSpace(childID)
	if parentKey == "" {
		return ""
	}
	if childID == "" {
		return parentKey + ":subtask"
	}
	return parentKey + ":" + childID
}

func (c *Config) investigationSpec(store *session.Store, inv llm.ToolInvocation, history []llm.Message, intent approvalIntent, wt *worktreeHandle) (*investigationSpec, error) {
	if c.Client == nil {
		return nil, errors.New("investigation requires a configured provider")
	}
	writable := wt != nil
	steps := maxSubtaskSteps
	offeredTools := investigationTools(c.Tools)
	if writable {
		steps = maxWritableSubtaskSteps
		offeredTools = writableSubtaskTools(c.Tools)
	}
	if limit, limited := c.EffectiveMaxSteps(); limited {
		steps = min(steps, limit)
	}
	childClient := c.Client.CloneWithCacheKey(subtaskCacheKey(c.Client.PromptCacheKey, store.ID))
	reviewerClient := c.Client.CloneWithCacheKey(approvalReviewCacheKey(c.Client.PromptCacheKey))
	s := &investigationSpec{
		Family: c.Session.OutputID(), TranscriptID: store.ID, Root: c.Exec.Root,
		Writable: writable, SandboxBin: c.Exec.BwrapPath,
		Sandbox: c.Exec.Sandbox, Untrusted: c.Exec.UntrustedWorkspace, ImageInput: c.Exec.ImageInput,
		Client: childClient, Reviewer: reviewerClient, Tools: offeredTools, History: history, Invocation: inv, Intent: intent,
		MaxSteps: steps, ContextLimit: c.ContextLimit, Attempts: c.MaxLLMAttempts,
		Trace:    c.TraceRequests,
		Headless: c.Headless, Deny: c.DenyInsteadOfPrompt, Doom: c.DoomLoopThreshold,
		HasContinuation: c.ConfirmContinuation != nil,
	}
	if wt != nil {
		s.WorktreeRoot = wt.dir
	}
	if c.Exec.Guidance != nil {
		s.GuidanceID = c.Exec.Guidance.FileID()
	}
	if h := c.Client.HTTP; h != nil {
		timeout := h.Timeout
		s.HTTPTimeout = &timeout
		reviewTimeout := h.Timeout
		s.ReviewTimeout = &reviewTimeout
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
	posts   chan struct{}
	inv     llm.ToolInvocation
	ctx     context.Context
	wt      *worktreeHandle
}

func isWritableDelegateArgs(argsJSON string) bool {
	var args struct {
		Writable bool `json:"writable"`
	}
	return json.Unmarshal([]byte(argsJSON), &args) == nil && args.Writable
}

func (c *Config) delegate(ctx context.Context, inv llm.ToolInvocation, intent approvalIntent, total *llm.Usage) (res tools.ToolResult, background *delegation, stopParent, toolErr error) {
	if c.Session == nil || c.Exec == nil {
		return res, nil, nil, errors.New("delegation requires a workspace and a parent session")
	}
	var args struct {
		Task         string `json:"task"`
		Context      string `json:"context"`
		Background   bool   `json:"background"`
		Writable     bool   `json:"writable"`
		KeepWorktree bool   `json:"keep_worktree"`
	}
	if err := json.Unmarshal([]byte(inv.Arguments), &args); err != nil {
		return res, nil, nil, err
	}
	if args.KeepWorktree && !args.Writable {
		return res, nil, nil, errors.New("keep_worktree requires writable=true")
	}
	if args.Writable && (c.ActiveToolMode() == ToolModePlan || (!toolOffered(c.Tools, "write") && !toolOffered(c.Tools, "edit") && !toolOffered(c.Tools, "bash"))) {
		return res, nil, nil, errors.New("writable delegation is not available in read-only mode")
	}
	if args.Background && c.background != nil && c.background.pending >= maxBackgroundSubtasks {
		return res, nil, nil, fmt.Errorf("all %d background investigation slots are occupied", maxBackgroundSubtasks)
	}
	var wt *worktreeHandle
	if args.Writable {
		var err error
		wt, err = createWorktree(ctx, c.Exec.Root, args.KeepWorktree)
		if err != nil {
			return res, nil, nil, err
		}
	}
	cleanupOnEarlyExit := true
	defer func() {
		if cleanupOnEarlyExit && wt != nil {
			wt.keep = false
			wt.cleanup()
		}
	}()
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
	// investigationModel applies only to foreground read-only calls. Background
	// and writable coding subagents inherit the parent's full model.
	choice := investigationChoice{inherit: true}
	if !args.Background && !args.Writable {
		var resolveErr error
		choice, resolveErr = c.resolveInvestigation()
		if resolveErr != nil || choice.reason != "" {
			res, stop, toolErr := c.finishUnavailable(ctx, store, inv, choice, resolveErr)
			return res, nil, stop, toolErr
		}
	}
	spec, specErr := c.investigationSpec(store, inv, history, intent, wt)
	model := c
	if spec != nil {
		model = applyInvestigation(spec, c, choice)
	}
	d := &delegation{parent: c, store: store, ctx: ctx, inv: inv, spec: spec, specErr: specErr, model: model, wt: wt}
	if args.Background {
		cleanupOnEarlyExit = false
		report := session.SubtaskResult{Status: "running", InvocationID: inv.ID, Transcript: store.Path}
		return tools.ToolResult{Status: tools.ResultBackground, Text: report.Text(), OutputFile: store.Path}, d, nil, nil
	}
	if err := c.Session.RecordSubtaskStart(inv, store.Path); err != nil {
		return res, nil, errors.Join(err, store.Close()), fmt.Errorf("save subtask reference: %w", err)
	}
	cleanupOnEarlyExit = false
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
	deadline := time.Now().Add(subtaskTimeout)
	if parentDeadline, ok := d.ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	d.ctx = d.parent.activeSubtasks.start(d.ctx, SubtaskStatus{InvocationID: inv.ID, ToolCallID: inv.ToolCallID,
		Transcript: d.store.Path, Background: background}, deadline)
	d.parent.emit(Event{Kind: EventSubtaskStarted, ToolName: inv.ToolName, ToolCallID: inv.ToolCallID,
		InvocationID: inv.ID, ToolOutputFile: d.store.Path, Background: background})
}

func (d *delegation) run() subtaskCompletion {
	defer d.wt.cleanup()
	inv := d.inv
	model := d.model
	if model == nil {
		model = d.parent
	}
	host := investigationHost{parent: d.parent, model: model, posts: d.posts}
	var result investigationResult
	if d.specErr != nil {
		result = failedInvestigation("error", d.specErr)
	} else {
		result = host.run(d.ctx, d.spec)
	}
	cancelErr := d.parent.activeSubtasks.finish(inv.ID)
	report := result.Report
	report.InvocationID, report.Transcript = inv.ID, d.store.Path
	if d.wt != nil {
		wtSummary := d.wt.summary(context.Background())
		merged, truncated := mergeWorktreeSummary(report.Result, wtSummary, session.MaxSubtaskResultBytes)
		report.Result = merged
		report.Truncated = report.Truncated || truncated
	}
	switch {
	case report.Reason == "forced_stop", report.Reason == "approval_detached":
	case errors.Is(cancelErr, context.Canceled):
		report.Status, report.Reason = "cancelled", string(TerminalAbort)
	case errors.Is(cancelErr, context.DeadlineExceeded):
		report.Status, report.Reason = "failed", "child_deadline"
	}
	var stopParent error
	if result.StorageError != "" {
		stopParent = errors.New(result.StorageError)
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
