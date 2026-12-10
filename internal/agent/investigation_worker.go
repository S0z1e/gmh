package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"minimalharness/internal/guidance"
	"minimalharness/internal/llm"
	"minimalharness/internal/plugins"
	"minimalharness/internal/session"
	"minimalharness/internal/textutil"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
	"minimalharness/internal/workspace"
)

const investigationArg = "--internal-foreground-investigation"

// The bootstrap, including provider credentials, travels only on a private
// pipe. The child receives the parent's admitted tool list and no job store.
type investigationSpec struct {
	Family, TranscriptID, Root, GuidanceID string
	Untrusted, Sandbox, ImageInput         bool
	Headless, Deny, Trace, Strict          bool
	HasContinuation                        bool
	MaxSteps, ContextLimit, Attempts, Doom int
	Client                                 *llm.Client
	Reviewer                               *llm.Client `json:",omitempty"` // parent model for automatic approvals
	SelectedModel                          bool        `json:",omitempty"` // foreground investigationModel override
	HTTPTimeout                            *time.Duration
	ReviewTimeout                          *time.Duration `json:",omitempty"`
	Tools                                  []llm.ToolDef
	Hooks                                  plugins.InvestigationHooks
	History                                []llm.Message
	Intent                                 approvalIntent
	Invocation                             llm.ToolInvocation
}

type investigationRequest struct {
	Kind, ID, Operation string
	Attempt             int
	Count               int64
	Trace               *llm.RequestTrace    `json:",omitempty"`
	Event               *Event               `json:",omitempty"`
	Approval            *ApprovalRequest     `json:",omitempty"`
	Continuation        *ContinuationRequest `json:",omitempty"`
	Result              *investigationResult `json:",omitempty"`
	Post                *providerPost        `json:",omitempty"`
}

type investigationResult struct {
	Report       session.SubtaskResult
	StorageError string
}

type investigationReply struct {
	Cancel              bool // asynchronous, never consumes the reply to a request
	Mode                string
	Approved            bool
	Decision            ContinuationDecision
	Error, StorageError string
	Quarantined         bool
	ChildStop           *turnbudget.ChildStop   `json:",omitempty"`
	Exceeded            *turnbudget.Exceeded    `json:",omitempty"`
	Unavailable         *turnbudget.Unavailable `json:",omitempty"`
	Detached, TimedOut  bool
	Provider            *providerFrame `json:",omitempty"`
}

func (r investigationReply) err() error {
	switch {
	case r.Detached:
		return ErrApprovalDetached
	case r.TimedOut:
		return ErrApprovalTimedOut
	case r.Error != "":
		return errors.New(r.Error)
	}
	return nil
}

type investigationPeer struct {
	reviewer  *llm.Client // parent's model for automatic approvals
	out       *json.Encoder
	writeMu   sync.Mutex
	exchanges sync.Map // attempt ID to *providerExchange
	replies   <-chan investigationReply
	strict    bool
}

// The serial child loop has at most one request outstanding. Losing the
// supervisor revokes the worker, including a callback stuck outside this loop.
func (p *investigationPeer) call(req investigationRequest) investigationReply {
	p.send(req)
	return <-p.replies
}

func (p *investigationPeer) send(req investigationRequest) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if err := p.out.Encode(req); err != nil {
		tools.ExitOrphanedInvestigation()
	}
}

func (p *investigationPeer) meter(c *Config, req investigationRequest) error {
	reply := p.call(req)
	switch {
	case reply.ChildStop != nil:
		c.resources.failure = reply.ChildStop
	case reply.Exceeded != nil:
		c.resources.failure = reply.Exceeded
	case reply.Unavailable != nil:
		c.resources.failure = reply.Unavailable
	}
	if reply.Quarantined {
		c.notePersistErr(errInvalidProviderUsage)
	} else if reply.StorageError != "" {
		c.noteStorageErr(errors.New(reply.StorageError))
	}
	if c.persistErr != nil {
		return c.persistErr
	}
	if err := c.budgetError(); err != nil {
		return err
	}
	return reply.err()
}

func init() {
	// Re-exec the running binary so CLI, TUI, RPC and embedded callers use
	// the same worker, including when running from a packaged installation.
	if len(os.Args) == 2 && os.Args[1] == investigationArg {
		os.Exit(serveInvestigation())
	}
}

func serveInvestigation() int {
	in := json.NewDecoder(os.Stdin)
	in.UseNumber()
	var spec investigationSpec
	if err := in.Decode(&spec); err != nil {
		return 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	replies := make(chan investigationReply)
	peer := &investigationPeer{out: json.NewEncoder(os.Stdout), replies: replies, strict: spec.Strict}
	go func() {
		for {
			var r investigationReply
			if err := in.Decode(&r); err != nil {
				tools.ExitOrphanedInvestigation()
				return
			}
			if r.Cancel {
				cancel()
			} else if r.Provider != nil {
				peer.receiveProviderFrame(r.Provider)
			} else {
				replies <- r
			}
		}
	}()
	result := peer.run(ctx, &spec)
	peer.send(investigationRequest{Kind: "finished", Result: &result})
	return 0
}

func failedInvestigation(reason string, err error) investigationResult {
	message := strings.ToValidUTF8(err.Error(), "\uFFFD")
	return investigationResult{Report: session.SubtaskResult{Status: "failed", Reason: reason, Result: textutil.Prefix(message, session.MaxSubtaskResultBytes), Truncated: len(message) > session.MaxSubtaskResultBytes}}
}

func (p *investigationPeer) run(ctx context.Context, s *investigationSpec) (result investigationResult) {
	store, err := session.OpenSubtaskWriter(s.Family, s.TranscriptID)
	if err != nil {
		result = failedInvestigation("error", err)
		result.StorageError = err.Error()
		return result
	}
	defer func() {
		if err := store.Close(); err != nil {
			result.StorageError = fmt.Sprintf("close subtask transcript: %v", err)
		}
	}()
	if err := store.CheckWorkspace(s.Root); err != nil {
		return failedInvestigation("error", err)
	}
	executor := &tools.Executor{InvestigationProcess: true, Root: s.Root, Sandbox: s.Sandbox, UntrustedWorkspace: s.Untrusted, ImageInput: s.ImageInput}
	if s.GuidanceID != "" && !s.Untrusted {
		id, err := workspace.Identify(s.Root)
		if err != nil || id.FileID != s.GuidanceID {
			return failedInvestigation("error", errors.New("trusted workspace identity changed"))
		}
		executor.Guidance = guidance.ForWorkspace(id)
	}
	if !s.Untrusted && len(s.Hooks.Programs) != 0 {
		reg, err := s.Hooks.Open(ctx, s.Root)
		if err != nil {
			return failedInvestigation("error", err)
		}
		executor.Plugins = reg
	}
	if s.HTTPTimeout != nil {
		s.Client.HTTP = &http.Client{Timeout: *s.HTTPTimeout, Transport: p}
	}
	p.reviewer = s.Client
	if s.Reviewer != nil {
		p.reviewer = s.Reviewer
		if s.ReviewTimeout != nil {
			p.reviewer.HTTP = &http.Client{Timeout: *s.ReviewTimeout, Transport: p}
		}
	}
	defs := investigationTools(s.Tools)
	c := &Config{
		worker: p, selectedModel: s.SelectedModel, Client: s.Client, Exec: executor, Session: store,
		Tools: defs, System: investigationPrompt(defs),
		MaxSteps: s.MaxSteps, ContextLimit: s.ContextLimit, MaxLLMAttempts: s.Attempts,
		Headless: s.Headless, DenyInsteadOfPrompt: s.Deny, DoomLoopThreshold: s.Doom,
		TraceRequests: s.Trace,
		OnEvent: func(e Event) {
			switch e.Kind {
			case EventStepUsage, EventLLMRequest, EventApproval, EventApprovalReview:
				e.SubtaskID = s.Invocation.ID
				p.call(investigationRequest{Kind: "event", Event: &e})
			}
		},
		Ask: func(req ApprovalRequest) (bool, error) {
			req.SubtaskID = s.Invocation.ID
			reply := p.call(investigationRequest{Kind: "ask", Approval: &req})
			return reply.Approved, reply.err()
		},
	}
	if s.HasContinuation {
		c.ConfirmContinuation = func(req ContinuationRequest) (ContinuationDecision, error) {
			req.SubtaskID = s.Invocation.ID
			reply := p.call(investigationRequest{Kind: "continue", Continuation: &req})
			return reply.Decision, reply.err()
		}
	}
	answer, _, runErr := c.runTask(ctx, s.History, s.Intent)
	result.Report = session.SubtaskResult{Status: "completed", Reason: string(c.LastTerminalReason)}
	if errors.Is(runErr, ErrApprovalDetached) {
		result.Report.Status, result.Report.Reason = "cancelled", "approval_detached"
	} else if errors.Is(runErr, errSubtaskApprovalUnavailable) {
		result.Report.Status, result.Report.Reason = "cancelled", "approval_unavailable"
	} else if ctx.Err() != nil {
		result.Report.Status, result.Report.Reason = "cancelled", string(TerminalAbort)
	} else if runErr != nil {
		result.Report.Status = "failed"
		if s.SelectedModel && modelRejected(runErr) {
			result.Report.Reason = reasonModelUnavailable
			if s.Client != nil {
				result.Report.Provider, result.Report.Model = s.Client.Provider, s.Client.Model
			}
		}
		if answer == "" {
			answer = runErr.Error()
		}
	}
	if executor.Plugins != nil && ctx.Err() == nil {
		answer = executor.Plugins.RunToolResultHooks(ctx, s.Invocation.ToolName, s.Invocation.Arguments, answer, runErr)
	}
	answer = strings.ToValidUTF8(answer, "\uFFFD")
	result.Report.Result = textutil.Prefix(answer, session.MaxSubtaskResultBytes)
	result.Report.Truncated = len(result.Report.Result) < len(answer)
	if c.persistErr != nil && !persistErrIsQuarantine(c.persistErr) {
		result.StorageError = c.persistErr.Error()
	}
	return result
}
