package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"minimalharness/internal/llm"
	"minimalharness/internal/plugins"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

const maxSubtaskSteps = 8
const maxSubtaskResultBytes = 4096

// An invocation owns its cancellation handle until its worker settles.
type activeSubtask struct {
	mu     sync.Mutex
	id     string
	cancel context.CancelFunc
}

func (s *activeSubtask) start(parent context.Context, id string) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	s.id, s.cancel = id, cancel
	return ctx
}

// finish settles a racing cancellation before making the child unavailable.
func (s *activeSubtask) finish(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := ctx.Err()
	s.cancel()
	s.id, s.cancel = "", nil
	return err
}

// CancelSubtask cancels the matching foreground child and leaves the parent
// turn running. An ID from an earlier invocation cannot stop a later child.
func (c *Config) CancelSubtask(invocationID string) bool {
	s := &c.activeSubtask
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil || s.id != invocationID {
		return false
	}
	s.cancel()
	return true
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
		if h.Transport != nil || h.Jar != nil {
			return nil, errors.New("cannot isolate the configured in-process HTTP transport or cookie jar")
		}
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

// A delivered report is a successful tool invocation even when the child was
// cancelled or hit its own step limit. A storage failure or a detached dialog
// also stops the parent after it saves the child's status and reference.
func (c *Config) delegate(ctx context.Context, inv llm.ToolInvocation, intent approvalIntent, total *llm.Usage) (res tools.ToolResult, stopParent, toolErr error) {
	if c.Session == nil || c.Exec == nil {
		return res, nil, errors.New("delegation requires a workspace and a parent session")
	}
	var args struct{ Task, Context string }
	if err := json.Unmarshal([]byte(inv.Arguments), &args); err != nil {
		return res, nil, err
	}
	store, err := c.Session.NewSubtask()
	if err != nil {
		return res, nil, fmt.Errorf("create subtask transcript: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			stopParent = fmt.Errorf("close subtask transcript: %w", err)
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
	childCtx := c.activeSubtask.start(ctx, inv.ID)
	c.emit(Event{Kind: EventSubtaskStarted, ToolName: inv.ToolName, ToolCallID: inv.ToolCallID, InvocationID: inv.ID, ToolOutputFile: store.Path})
	spec, err := c.investigationSpec(store, inv, history, intent)
	var result investigationResult
	if err != nil {
		result = failedInvestigation("error", err)
	} else {
		host := investigationHost{parent: c, accounting: Config{
			Session: c.Session, UsageRates: c.UsageRates,
			resources: &turnResources{turnMeter: c.resources.turnMeter},
		}}
		result = host.run(childCtx, spec)
		c.addObservedUsage(total, host.spent)
		stopParent = host.accounting.persistErr
	}
	cancelErr := c.activeSubtask.finish(childCtx)
	report := result.Report
	report.Transcript = store.Path
	if report.Reason != "forced_stop" {
		switch cancelErr {
		case context.Canceled:
			report.Status, report.Reason = "cancelled", string(TerminalAbort)
		case context.DeadlineExceeded:
			report.Status = "failed"
			var exceeded *turnbudget.Exceeded
			if errors.As(c.budgetError(), &exceeded) {
				report.Reason = string(TerminalBudgetExceeded)
			}
		}
	}
	if result.StorageError != "" {
		stopParent = errors.New(result.StorageError)
	}
	if stopParent == nil && result.Detached {
		stopParent = ErrApprovalDetached
	}
	return tools.ToolResult{Text: report.Text(), OutputFile: store.Path, Truncated: report.Truncated}, stopParent, nil
}
