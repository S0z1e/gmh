// Package agent runs the single loop: LLM -> tool calls -> observe -> repeat.
// Approval is a commitment/UX boundary, not a sandbox: with bash available,
// denying write/edit can be bypassed. Run on disposable copies or in a container.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"nook/internal/approvalmode"
	"nook/internal/checkpoint"
	"nook/internal/llm"
	"nook/internal/session"
	"nook/internal/textutil"
	"nook/internal/toolargs"
	"nook/internal/tools"
	"nook/internal/verification"
)

// DefaultMaxSteps bounds agent steps per turn when Config.MaxSteps is 0 (omitted).
const DefaultMaxSteps = 50

type Config struct {
	worker         *investigationPeer
	selectedModel  bool // this child applied investigationModel
	activeSubtasks activeSubtasks
	background     *backgroundSubtasks
	providerRelays providerRelaySlots
	eventMu        sync.Mutex
	Client         *llm.Client
	// ProviderName is the Select key of the provider this client is using.
	// Empty means the top-level shorthand from startup: delegation keeps the
	// parent model and does not follow a provider added later. A non-empty
	// key is looked up again, so a later defaultProvider does not retarget it.
	// ConfigPath is an explicit config file; empty reloads the trust-filtered
	// global and project files at delegation time.
	ProviderName   string
	ConfigPath     string
	Exec           *tools.Executor
	Tools          []llm.ToolDef
	DeferredTools  []llm.ToolDef
	System         string
	modeMu         sync.RWMutex
	Mode           string   // see internal/approvalmode
	ToolMode       ToolMode // see toolmode.go (default when empty)
	ContextLimit   int
	CompactHistory func(context.Context, []llm.Message) (string, llm.Usage, error)
	OnCompact      func(history []llm.Message, usage llm.Usage, archive string)
	// MaxSteps bounds model steps per turn: 0 applies DefaultMaxSteps (50),
	// positive values set that cap, and negative values disable the cap (unlimited).
	MaxSteps     int
	Session      *session.Store
	Verification *verification.Policy
	verifier     *verificationRun
	// OnEvent receives every loop event; the caller renders them.
	// (There is no OnText: streamed text arrives as TextDelta events.)
	OnEvent func(Event)
	// ReceiveSteering delivers user follow-ups at model or tool boundaries.
	// When finishing is true and nothing is delivered, it closes intake.
	ReceiveSteering func(finishing bool, deliver func(string) bool)
	// TraceRequests emits content-free request diagnostics and audits each attempt.
	TraceRequests bool
	Ask           func(ApprovalRequest) (bool, error) // nil = use stdin prompt
	// ConfirmContinuation is the doom-loop guard's seam: it asks the
	// user whether a tool call repeated Threshold times may continue,
	// with "once" / "session" / "deny" (and optionally updated
	// arguments). It is deliberately separate from Ask: the question
	// is about the shape of the conversation, not whether a tool
	// may act, so no approval rule or mode may answer it. Nil means
	// nobody can be asked (headless): the guard denies.
	ConfirmContinuation func(req ContinuationRequest) (ContinuationDecision, error)
	// DoomLoopThreshold overrides RepeatedToolCallThreshold (0 = default).
	DoomLoopThreshold int
	// MaxLLMAttempts caps LLM calls per step, including retries of
	// transient failures (0 = default 4: the first attempt plus up
	// to 3 retries; 1 = no retry).
	MaxLLMAttempts int
	// MaxFailedFixAttempts bounds consecutive failed tool attempts
	// without proven state change or a successful rerun of a
	// previously failing invocation (0 = default 3).
	MaxFailedFixAttempts int
	// DrainTimeout bounds how long drainPending waits for still-
	// running background jobs when a turn would otherwise end
	// (0 = default 30s). After the bound the turn ends with the
	// jobs still running, and their output paths are reported so
	// the model can read partial output; a job already reported
	// still-running in an earlier turn is not waited on again.
	DrainTimeout time.Duration
	// AskQuestion is the structured-question seam for the ask_user
	// tool: it asks the user the request's questions and returns
	// their answers. Nil means nobody can be asked (headless): the
	// loop tells the model to proceed on its best judgement.
	AskQuestion func(req QuestionRequest) (QuestionAnswers, error)
	// DenyInsteadOfPrompt refuses any tool call that needs approval.
	DenyInsteadOfPrompt bool
	// Headless means there is no interactive approval prompt.
	Headless bool

	// LastPromptTokens is the prompt-token count of the most recent LLM
	// call in the last Run: the current context size, since history is
	// resent in full each time. Used for the compaction trigger.
	LastPromptTokens   int
	lastPromptEstimate int
	// LastTerminalReason is why the most recent Run ended, in the
	// structured form the RPC server reports as agent_settled.reason.
	LastTerminalReason TerminalReason
	LastTaskOutcome    TaskOutcome

	// doomLoop is the per-Config guard: its streak and session
	// allowlist outlive one turn, like Qwen's agent-context guard.
	doomLoop          *DoomLoopGuard
	stepID            string
	persistErr        error
	persistErrEmitted bool
	progress          *turnProgress
}

// ApprovalMode returns the current approval policy safely across goroutines.
func (c *Config) ApprovalMode() string {
	if c.worker != nil {
		return c.worker.call(investigationRequest{Kind: "approval_mode"}).Mode
	}
	c.modeMu.RLock()
	m := c.Mode
	c.modeMu.RUnlock()
	return m
}

// SetApprovalMode updates the approval policy safely across goroutines.
func (c *Config) SetApprovalMode(mode string) {
	c.modeMu.Lock()
	c.Mode = mode
	c.modeMu.Unlock()
}

// ActiveToolMode returns the loop's active tool policy safely across goroutines.
// Empty defaults to ToolModeDefault.
func (c *Config) ActiveToolMode() ToolMode {
	if c == nil {
		return ToolModeDefault
	}
	c.modeMu.RLock()
	m := c.ToolMode
	c.modeMu.RUnlock()
	if m == "" {
		return ToolModeDefault
	}
	return m
}

// SetToolMode updates the loop's active tool policy safely across goroutines
// without mutating Config.Tools on the wire.
func (c *Config) SetToolMode(mode ToolMode) {
	c.modeMu.Lock()
	c.ToolMode = mode
	c.modeMu.Unlock()
}

// DoomLoop returns the Config's guard, creating it on first use.
func (c *Config) DoomLoop() *DoomLoopGuard {
	if c.doomLoop == nil {
		c.doomLoop = NewDoomLoopGuard(c.DoomLoopThreshold)
	}
	return c.doomLoop
}

// EffectiveMaxSteps resolves MaxSteps into the active per-turn step limit.
// Zero (omitted) applies DefaultMaxSteps; negative values disable the cap.
func (c *Config) EffectiveMaxSteps() (limit int, limited bool) {
	if c == nil || c.MaxSteps == 0 {
		return DefaultMaxSteps, true
	}
	if c.MaxSteps < 0 {
		return 0, false
	}
	return c.MaxSteps, true
}

func (c *Config) emit(e Event) {
	e.StepID = c.stepID
	if e.Kind == EventDone || e.Kind == EventError {
		if c.background != nil {
			c.settleBackgroundSubtasks(nil)
			c.addObservedUsage(&e.Usage, c.background.usage)
		}
		if c.persistErr != nil {
			e.Kind, e.Err, e.TerminalReason, e.TaskOutcome = EventError, c.persistErr, TerminalError, OutcomeIncomplete
			c.LastTerminalReason = TerminalError
			c.persistErrEmitted = true
		}
	}
	if e.Kind == EventDone || e.Kind == EventError {
		if e.TaskOutcome == "" {
			e.TaskOutcome = TaskOutcomeForReason(e.TerminalReason)
		}
		c.LastTaskOutcome = e.TaskOutcome
	}
	if e.Kind == EventToolEnd || e.Kind == EventToolBackgroundDone {
		if e.ToolErr != nil && e.ToolStatus != tools.ResultDeferred {
			e.ToolStatus = tools.ResultError
		} else if e.ToolStatus == "" {
			e.ToolStatus = tools.ResultSuccess
		}
	}
	c.publishEvent(e)
}

// Child steps keep their original step IDs. Renderers receive one callback at
// a time, even when multiple provider streams finish together.
func (c *Config) publishEvent(e Event) {
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	if c.OnEvent != nil {
		c.OnEvent(e)
	}
}

func ToolDefs() []llm.ToolDef { return tools.Defs() }

func (c *Config) validateArgs(name, args string) error {
	for _, def := range c.Tools {
		if def.Function.Name == name {
			return toolargs.Validate(def.Function.Parameters, args)
		}
	}
	for _, def := range c.DeferredTools {
		if def.Function.Name == name {
			return toolargs.Validate(def.Function.Parameters, args)
		}
	}
	return fmt.Errorf("tool %s not offered in this turn", name)
}

func (c *Config) invalidArgs(msgs []llm.Message, tc llm.ToolCall, err error) []llm.Message {
	obs := fmt.Sprintf("Error: invalid %s arguments: %v", tc.Function.Name, err)
	c.emit(Event{Kind: EventToolStart, ToolName: tc.Function.Name, ToolArgs: tc.Function.Arguments, ToolCallID: tc.ID})
	c.emit(Event{Kind: EventToolEnd, ToolName: tc.Function.Name, ToolCallID: tc.ID, ToolOutput: obs, ToolErr: err})
	m := llm.Message{Role: "tool", Kind: notExecutedKind, ToolCallID: tc.ID, ToolError: true, Content: obs}
	if c.Session != nil {
		c.persist(m)
	}
	return append(msgs, m)
}

// checkRepeatedCall runs the doom-loop guard for one requested
// call. It returns the arguments to execute (possibly the user's
// edited version), whether the call may run, the outcome source when
// not allowed, and any prompt error. A denied call must end the turn:
// the caller reports it with TerminalRepeatedToolCallDenied.
func (c *Config) checkRepeatedCall(ctx context.Context, toolName, argsJSON string) (string, bool, string, error) {
	guard := c.DoomLoop()
	detected, det := guard.Check(toolName, argsJSON)
	if !detected {
		return argsJSON, true, "", nil
	}
	// Headless (no one to ask, or approvals denied without asking):
	// deny. A headless run must never assume the user would continue.
	if ctx.Err() != nil {
		return argsJSON, false, tools.AuditSourceCancelled, ctx.Err()
	}
	if c.ConfirmContinuation == nil || c.DenyInsteadOfPrompt {
		return argsJSON, false, tools.AuditSourcePolicy, nil
	}
	dec, err := c.ConfirmContinuation(ContinuationRequest{
		Context:  ctx,
		StepID:   c.stepID,
		ToolName: det.ToolName, RepeatCount: det.RepeatCount,
		Threshold: det.Threshold, InputPreview: det.InputPreview,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrApprovalTimedOut):
			return argsJSON, false, tools.AuditSourceTimeout, err
		case errors.Is(err, ErrApprovalDetached):
			return argsJSON, false, tools.AuditSourceDetached, err
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return argsJSON, false, tools.AuditSourceCancelled, err
		default:
			return argsJSON, false, tools.AuditSourceUser, err
		}
	}
	key := det.InputKey
	useArgs := argsJSON
	if dec.UpdatedArgs != "" {
		useArgs = c.verificationArguments(toolName, dec.UpdatedArgs)
		key = CanonicalToolKey(toolName, useArgs)
	}
	switch dec.Outcome {
	case ContinuationSession:
		guard.AllowSession(key)
		return useArgs, true, "", nil
	case ContinuationOnce:
		guard.AllowOnce(key)
		return useArgs, true, "", nil
	default:
		return argsJSON, false, tools.AuditSourceUser, nil
	}
}

// askUser runs one ask_user tool call: validate the questions,
// ask them through the AskQuestion seam, and render the answers
// as the observation. Invalid arguments and a cancelled question
// are observations, not turn errors, so the model can recover.
func (c *Config) askUser(ctx context.Context, argsJSON string) (string, *string, error) {
	req, err := ParseAskUserArgs(argsJSON)
	if err != nil {
		return "", nil, &tools.InputError{Err: err}
	}
	if c.AskQuestion == nil || ctx.Err() != nil {
		return "No one is available to answer questions right now. Proceed with your best judgement and state the assumptions you made.", nil, nil
	}
	req.Context = ctx
	ans, err := c.AskQuestion(req)
	if errors.Is(err, ErrApprovalDetached) || ctx.Err() != nil {
		if err == nil {
			err = ctx.Err()
		}
		return "", nil, err
	}
	if err != nil {
		return "The questions were cancelled. Proceed with your best judgement and state the assumptions you made.", nil, nil
	}
	for _, a := range ans.Answers {
		if a.Question >= 0 && a.Question < len(req.Questions) && (len(a.Selected) > 0 || strings.TrimSpace(a.Custom) != "") {
			text := FormatAnswers(req, ans)
			data, err := json.Marshal(struct {
				Questions []Question       `json:"questions"`
				Answers   []QuestionAnswer `json:"answers"`
			}{req.Questions, ans.Answers})
			if err != nil {
				return "", nil, err
			}
			source := string(data)
			return text, &source, nil
		}
	}
	return "No answers were provided. Proceed with your best judgement and state the assumptions you made.", nil, nil
}

// ApprovalRequired applies the tool policy to an invocation under the given mode.
func (c *Config) ApprovalRequired(mode string, req ApprovalRequest) bool {
	if mode == approvalmode.FullAccess {
		return false
	}
	if req.Protected {
		return true
	}
	name := req.ToolName
	if name == tools.GitStatusTool && c.Exec != nil && c.Exec.Sandbox {
		return true // linked metadata may be outside the shell sandbox
	}
	if name == "write" || name == "edit" {
		var target struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(req.Arguments), &target) == nil && c.Exec != nil && tools.IsProtectedWorkspacePath(c.Exec.Root, target.Path) {
			return true
		}
	}
	if name == tools.ApplyPatchTool && c.Exec != nil {
		var args tools.ApplyPatchArgs
		if json.Unmarshal([]byte(req.Arguments), &args) == nil {
			for _, p := range tools.PatchTargetPaths(args.Patch) {
				if tools.IsProtectedWorkspacePath(c.Exec.Root, p) {
					return true
				}
			}
		}
	}
	if mode == approvalmode.Auto {
		return false
	}
	// Network and plugin tools can send data or cause side effects.
	switch name {
	case "read", "grep", "glob", "load_skill", "ask_user", tools.GuidanceTool, tools.LSPTool, tools.MemoryTool:
		return false
	case tools.DelegateTool:
		var args struct {
			Writable bool `json:"writable"`
		}
		if json.Unmarshal([]byte(req.Arguments), &args) == nil && args.Writable {
			return true
		}
		return false
	}
	return true
}

// toolOffered reports whether name is in the turn's offered tool
// list (c.Tools). Plan mode removes write/edit/bash from that list,
// and this is what stops a hallucinated call from running.
func toolOffered(tools []llm.ToolDef, name string) bool {
	for _, d := range tools {
		if d.Function.Name == name {
			return true
		}
	}
	return false
}

// execBash runs a bash tool call, backgrounding it when it runs past
// the executor's threshold. It returns the observation for the model
// and, when backgrounded, the job so Run can feed its result back
// later. A call that finishes within the threshold (or with
// backgrounding disabled) returns a nil job and a normal observation.
// A call with background:true backgrounds at once, without waiting
// out the threshold, for commands that never exit on their own.
func (c *Config) execBash(ctx context.Context, tc llm.ToolCall) (tools.ToolResult, *tools.Job, error) {
	var args tools.BashArgs
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return tools.ToolResult{}, nil, &tools.InputError{Err: fmt.Errorf("bad bash args: %w", err)}
	}
	backgrounded := func(job *tools.Job) (tools.ToolResult, *tools.Job, error) {
		c.emit(Event{Kind: EventToolBackgrounded, ToolName: "bash", ToolCallID: tc.ID, InvocationID: job.InvocationID, ToolArgs: tc.Function.Arguments, JobID: job.ID})
		text := fmt.Sprintf("Command is still running in the background (job %s). Continue with other work; its output will be delivered automatically when it finishes. Do not re-run the command.", job.ID)
		if job.OutputFile != "" {
			text += fmt.Sprintf(" Read partial output with read %q.", job.OutputFile)
		}
		return tools.ToolResult{Text: text, Status: tools.ResultBackground, OutputFile: job.OutputFile}, job, nil
	}
	if strings.TrimSpace(args.KillJobID) != "" {
		res, err := c.Exec.Dispatch(ctx, "bash", tc.Function.Arguments)
		return res, nil, err
	}
	if args.Background {
		job, err := c.Exec.BashBackground(ctx, args)
		if err != nil {
			return tools.ToolResult{}, nil, err
		}
		return backgrounded(job)
	}
	if c.Exec.BackgroundThreshold <= 0 {
		res, err := c.Exec.Dispatch(ctx, "bash", tc.Function.Arguments)
		return res, nil, err
	}
	job, err := c.Exec.BashForeground(ctx, args)
	if err != nil {
		return tools.ToolResult{}, nil, err
	}
	deliver := func() (tools.ToolResult, *tools.Job, error) {
		r, _ := job.Result()
		c.Exec.ForgetJob(job)
		status := tools.ResultSuccess
		if r.Err != nil {
			status = tools.ResultError
		}
		return tools.ToolResult{Text: r.Output, Status: status, ExitCode: &r.ExitCode, OutputFile: job.OutputFile}, nil, r.Err
	}
	timer := time.NewTimer(c.Exec.BackgroundThreshold)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		job.Cancel()
		<-job.Done()
		return deliver()
	case <-job.Done():
		return deliver()
	case <-timer.C:
		if job.Status() != tools.JobRunning {
			return deliver()
		}
		job.Detach()
		return backgrounded(job)
	}
}

// jobResultMessage renders a finished background job the way
// drainPending does: exit code, error if any, and capped output.
// It is a user message, never a second tool message for the same
// call id — the API rejects that with 400.
func jobResultMessage(job *tools.Job, res tools.JobResult) (string, error) {
	res.Output = strings.ToValidUTF8(res.Output, "\uFFFD")
	if res.Err != nil {
		// A timeout kill is not a failure of the command itself:
		// say so, and point at the output file (a killed dev
		// server's partial output is still worth reading).
		if tools.IsTimeout(res.Err) {
			if job.OutputFile != "" {
				return fmt.Sprintf("Background job %s was killed by its timeout: %v. Its partial output is in %s.\nOutput:\n%s", job.ID, res.Err, job.OutputFile, capText(res.Output, 32*1024)), res.Err
			}
			return fmt.Sprintf("Background job %s was killed by its timeout: %v.\nOutput:\n%s", job.ID, res.Err, capText(res.Output, 32*1024)), res.Err
		}
		return fmt.Sprintf("Background job %s finished with error: %v (exit %d).\nOutput:\n%s", job.ID, res.Err, res.ExitCode, capText(res.Output, 32*1024)), res.Err
	}
	return fmt.Sprintf("Background job %s finished (exit %d).\nOutput:\n%s", job.ID, res.ExitCode, capText(res.Output, 32*1024)), nil
}

// collectFinishedJobs appends a user message for each pending job
// that finished since the last step, in completion order, and drops
// them from pending. It never blocks: a still-running job stays
// pending for a later step or the turn-end drain.
func (c *Config) collectFinishedJobs(msgs []llm.Message, pending []pendingJob) ([]llm.Message, []pendingJob) {
	var done, rest []pendingJob
	cutoff := time.Now()
	if c.Exec != nil {
		for _, job := range c.Exec.Jobs() {
			if !job.Delivered() && !slices.ContainsFunc(pending, func(p pendingJob) bool { return p.job == job }) {
				pending = append(pending, pendingJob{callID: job.ToolCallID, job: job})
			}
		}
	}
	for _, p := range pending {
		switch p.job.Status() {
		case tools.JobDone:
			if p.job.Delivered() {
				continue
			}
			if finished, ok := p.job.FinishedAt(); ok && !finished.After(cutoff) {
				done = append(done, p)
			} else if !p.job.Reported() {
				rest = append(rest, p)
			}
		default: // JobRunning
			if !p.job.Reported() {
				// Already-reported running jobs remain only in the registry:
				// they must not force another drain or discard a final answer.
				rest = append(rest, p)
			}
		}
	}
	if len(done) == 0 {
		return msgs, rest
	}
	sort.Slice(done, func(i, j int) bool {
		ti, _ := done[i].job.FinishedAt()
		tj, _ := done[j].job.FinishedAt()
		return ti.Before(tj)
	})
	for _, p := range done {
		res, _ := p.job.Result()
		obs, toolErr := jobResultMessage(p.job, res)
		obs = c.progressJob(p.job, res, obs)
		msgs = append(msgs, pendingStopCompletion(msgs, p.job, res, obs))
		if c.Session != nil {
			c.persist(msgs[len(msgs)-1])
		}
		if c.persistErr != nil {
			return msgs, pending
		}
		p.job.MarkDelivered()
		c.emit(backgroundDoneEvent(p.job, res, obs, toolErr))
	}
	return msgs, rest
}

// pendingJob is one backgrounded bash call waiting for its result.
// A slice, not a map keyed by call id: two calls must never share an
// entry even if a provider ever reuses a call id.
type pendingJob struct {
	callID string
	job    *tools.Job
}

type jobDelivery struct {
	job    *tools.Job
	result tools.JobResult
	output string
}

// A stop can finish alongside other jobs. Persist every ready outcome in
// completion order before the next tool can produce a newer observation.
func (c *Config) stoppedJobDeliveries() []jobDelivery {
	var deliveries []jobDelivery
	cutoff := time.Now()
	for _, job := range c.Exec.Jobs() {
		if result, done := job.Result(); done && !job.Delivered() {
			if finished, _ := job.FinishedAt(); !finished.After(cutoff) {
				deliveries = append(deliveries, jobDelivery{job: job, result: result})
			}
		}
	}
	sort.SliceStable(deliveries, func(i, j int) bool {
		iTime, _ := deliveries[i].job.FinishedAt()
		jTime, _ := deliveries[j].job.FinishedAt()
		return iTime.Before(jTime)
	})
	for i := range deliveries {
		d := &deliveries[i]
		d.output, _ = jobResultMessage(d.job, d.result)
		d.output = c.progressJob(d.job, d.result, d.output)
	}
	return deliveries
}

// drainTimeout returns the bound for one drainPending wait
// (0 = default 30s). 30s is long enough for a job in its final
// seconds to finish — builds and tests usually land within seconds
// of the model stopping — and short enough that a hung turn ends
// promptly. The bound is paid at most once per job: a job already
// reported still-running is never waited on again (see below).
func (c *Config) drainTimeout() time.Duration {
	if c.DrainTimeout > 0 {
		return c.DrainTimeout
	}
	return 30 * time.Second
}

// drainPending waits for the jobs still running and feeds each result
// back as a user message (appended to msgs and the session), then
// returns the extended msgs. The result is a user message, NOT a
// second tool message for the same call id: the call already has its
// tool result (the "still running" observation), and a second one
// with the same id is a 400 from the API (verified live, P2-8). The
// output is capped like a recent tool result: the fed-back message is
// a user message, so truncateToolResults never trims it.
//
// The wait is BOUNDED (see drainTimeout): a job that never finishes
// — a dev server, a watcher — must not block turn end forever (the
// café deadlock). After the bound the turn ends with the jobs still
// running, and a user message lists them with their output file
// paths, so the model can read partial output. Their results surface
// at the next turn: Run re-attaches unfinished jobs from the
// registry, and collectFinishedJobs delivers them when they finish.
// A job already reported still-running is not waited on again.
func (c *Config) drainPending(ctx context.Context, msgs []llm.Message, pending []pendingJob) ([]llm.Message, error) {
	jobs := make([]*tools.Job, 0, len(pending))
	jobIDs := make([]string, 0, len(pending))
	for _, p := range pending {
		jobs = append(jobs, p.job)
		jobIDs = append(jobIDs, p.job.ID)
	}
	// Deliver jobs that already finished, in completion order.
	// Jobs already reported still-running in an earlier turn are
	// never waited on again: the model already knows about them,
	// so they must not make the next turn pay the bound too.
	var freshJobs []*tools.Job
	for _, job := range jobs {
		if job.Status() == tools.JobRunning && !job.Reported() {
			freshJobs = append(freshJobs, job)
		}
	}
	// Completion callbacks may release another job after a collector's
	// cutoff. Rescan after each delivery batch before classifying unfinished
	// work or returning to a provider request. Each pass delivers new jobs.
	collectReady := func() {
		for {
			before := len(msgs)
			msgs, _ = c.collectFinishedJobs(msgs, pending)
			if c.persistErr != nil || len(msgs) == before {
				return
			}
		}
	}
	collectReady()
	if c.persistErr != nil {
		return msgs, c.persistErr
	}
	freshJobs = slices.DeleteFunc(freshJobs, func(job *tools.Job) bool { return job.Delivered() })
	if len(freshJobs) == 0 || ctx.Err() != nil {
		// Nothing new to wait for: the only unfinished jobs are
		// ones the model was already told about.
		return msgs, ctx.Err()
	}
	c.emit(Event{Kind: EventBackgroundWait, Text: strings.Join(jobIDs, ", ")})
	// Deliver in completion order, not submission order: a slow
	// job must not hold back results that are already ready. One
	// goroutine per job signals a shared channel when its job
	// finishes.
	drainStop := make(chan struct{})
	defer close(drainStop)
	done := make(chan *tools.Job, len(freshJobs))
	for _, job := range freshJobs {
		go func(j *tools.Job) {
			select {
			case <-j.Done():
				done <- j
			case <-drainStop:
			}
		}(job)
	}
	bound := c.drainTimeout()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	remaining := len(freshJobs)
	for remaining > 0 {
		select {
		case <-done:
			collectReady()
			if c.persistErr != nil {
				return msgs, c.persistErr
			}
			remaining--
		case <-timer.C:
			collectReady()
			if c.persistErr != nil {
				return msgs, c.persistErr
			}
			// Bound reached: end the turn with the jobs still
			// running instead of waiting forever. Report each
			// one with its output file path so the model can
			// read partial output; mark them reported so the
			// next turn's drain does not wait on them again.
			var still []*tools.Job
			for _, job := range freshJobs {
				if !job.Delivered() {
					still = append(still, job)
				}
			}
			if len(still) > 0 {
				var b strings.Builder
				fmt.Fprintf(&b, "Background jobs still running after the %s drain bound; the turn ends with them running. Their results will be delivered when they finish.", bound)
				for _, job := range still {
					job.MarkReported()
					if job.OutputFile != "" {
						fmt.Fprintf(&b, "\n- %s (job %s): read its partial output so far with read %q.", job.Command, job.ID, job.OutputFile)
					} else {
						fmt.Fprintf(&b, "\n- %s (job %s): still running.", job.Command, job.ID)
					}
				}
				var snapshots []checkpoint.Job
				for _, job := range still {
					snapshots = append(snapshots, snapshotJob(job, false))
				}
				msgs = append(msgs, llm.Message{Role: "user", Kind: "job", Content: b.String(), Observation: &llm.ToolObservation{Tool: "bash", Jobs: snapshots}})
				if c.Session != nil {
					c.persist(msgs[len(msgs)-1])
				}
			}
			return msgs, ctx.Err()
		case <-ctx.Done():
			collectReady()
			if c.persistErr != nil {
				return msgs, c.persistErr
			}
			return msgs, ctx.Err()
		}
	}
	return msgs, ctx.Err()
}

// MaxStopBlocks caps consecutive turn-end vetoes by stop hooks,
// after Claude Code's Stop hook (8): after that many blocks the
// turn is allowed to end anyway, so a broken check cannot trap the
// model forever.
const MaxStopBlocks = 8

// DefaultMaxFailedFixAttempts bounds failed tool attempts without proven state
// change or a successful rerun of a previously failing invocation when
// Config.MaxFailedFixAttempts is 0 (omitted).
const DefaultMaxFailedFixAttempts = 3

// maxLLMAttempts returns the per-step LLM attempt budget.
func (c *Config) maxLLMAttempts() int {
	if c.MaxLLMAttempts <= 0 {
		return 4
	}
	return c.MaxLLMAttempts
}

// maxFailedFixAttempts returns the consecutive-failure budget.
func (c *Config) maxFailedFixAttempts() int {
	if c.MaxFailedFixAttempts <= 0 {
		return DefaultMaxFailedFixAttempts
	}
	return c.MaxFailedFixAttempts
}

// retryDelay is the backoff before attempt `attempt+1`, after
// attempt `attempt` failed: exponential 2s, 4s, 8s, capped at 16s.
// A Retry-After delay from the provider replaces the backoff,
// capped at 60s.
func retryDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > 60*time.Second {
			return 60 * time.Second
		}
		return retryAfter
	}
	d := time.Duration(1<<uint(attempt)) * time.Second
	if d > 16*time.Second {
		return 16 * time.Second
	}
	return d
}

// sleepCtx sleeps for d unless the context dies first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// streamStep wraps Client.Stream with bounded retries of transient
// LLM failures (a flapping gateway's 403/429/5xx, a dropped
// connection, a stream cut off mid-reply): one failed call must not
// end the turn. It returns the number of attempts used and the final
// error (nil on success). It never retries a cancelled context or a
// non-retryable error, and each retry is announced with an
// EventStepRetry. A completed message is never replayed: once onDone
// has run (doneSeen), the reply already exists, so the call is not
// retried even if it then errors. A stream cut off after partial
// output IS retried: the partial reply is discarded first — an
// EventStepDiscard tells every renderer to drop what it showed for
// this step, and onRetry resets the caller's per-attempt state —
// then the call is replayed from scratch, so the GUI never shows
// the half-reply followed by the replay.
func (c *Config) streamStep(ctx context.Context, operation string, apiMsgs []llm.Message, tools []llm.ToolDef, onText func(string), onDone func(llm.Message, llm.Usage), onThinking func(string), onRetry func()) (int, llm.Usage, error) {
	c.stepID = rand.Text()
	attempts := c.maxLLMAttempts()
	var err error
	var spent llm.Usage
	for attempt := 1; attempt <= attempts; attempt++ {
		requestCtx := c.requestContext(ctx, operation, attempt, &spent)
		outputSeen := false
		doneSeen := false
		wrappedText := func(s string) {
			if onText != nil {
				outputSeen = true
				onText(s)
			}
		}
		wrappedDone := func(m llm.Message, u llm.Usage) {
			outputSeen = true
			doneSeen = true
			if onDone != nil {
				onDone(m, u)
			}
		}
		wrappedThinking := func(s string) {
			if onThinking != nil {
				outputSeen = true
				onThinking(s)
			}
		}
		err = c.Client.Stream(requestCtx, apiMsgs, tools, wrappedText, wrappedDone, wrappedThinking)
		if c.persistErr != nil {
			return attempt, spent, c.persistErr
		}
		if err == nil {
			return attempt, spent, nil
		}
		contextOverflow := llm.IsContextLengthExceeded(err)
		retry := !doneSeen && !contextOverflow && ctx.Err() == nil && llm.IsRetryable(err) && attempt < attempts
		var protocolErr *llm.ProtocolError
		if !doneSeen && outputSeen && (retry || contextOverflow || errors.As(err, &protocolErr)) {
			next := 0
			if retry {
				next = attempt + 1
			}
			c.emit(Event{Kind: EventStepDiscard, Text: fmt.Sprintf("LLM stream cut off after partial output (%v); discarding the partial reply", err), RetryAttempt: next})
			if onRetry != nil {
				onRetry()
			}
		}
		if !retry {
			return attempt, spent, err
		}
		delay := retryDelay(attempt, llm.RetryAfter(err))
		c.emit(Event{Kind: EventStepRetry, Text: fmt.Sprintf("%s failed (attempt %d/%d): %v; retrying in %s", operation, attempt, attempts, err, delay), RetryAttempt: attempt + 1})
		if !sleepCtx(ctx, delay) {
			return attempt, spent, err
		}
	}
	return attempts, spent, err
}

// Run executes one user turn. It appends messages to the session store
// and returns the assistant's final text, total tokens used, and error.
func (c *Config) Run(ctx context.Context, history []llm.Message) (string, llm.Usage, error) {
	var task string
	for i := len(history) - 1; i >= 0; i-- {
		if m := history[i]; m.Role == "user" && (m.Kind == "task" || m.Kind == "") {
			task = m.Content
			break
		}
	}
	return c.RunTask(ctx, history, task)
}

// RunTask takes the user's original task separately from agent history so
// context hooks and compaction cannot change the authority used by the reviewer.
func (c *Config) RunTask(ctx context.Context, history []llm.Message, task string) (string, llm.Usage, error) {
	return c.runTask(ctx, history, approvalIntent{Task: task})
}

func (c *Config) runTask(ctx context.Context, history []llm.Message, reviewIntent approvalIntent) (text string, runUsage llm.Usage, runErr error) {
	defer func() { c.background = nil }()
	c.stepID = ""
	c.persistErr = nil
	c.persistErrEmitted = false
	c.LastTerminalReason = ""
	c.LastTaskOutcome = ""
	c.verifier = nil
	for _, m := range history {
		if m.Kind == "checkpoint" {
			if _, err := checkpoint.Decode([]byte(m.Content)); err != nil {
				c.LastTerminalReason = TerminalError
				err = fmt.Errorf("invalid historical checkpoint: %w", err)
				c.emit(Event{Kind: EventError, Err: err, TerminalReason: TerminalError})
				return "", llm.Usage{}, err
			}
		}
	}
	if c.Verification != nil && len(c.Verification.Required) > 0 {
		if err := c.Verification.Validate(); err != nil {
			c.LastTerminalReason = TerminalError
			c.emit(Event{Kind: EventError, Err: err, TerminalReason: TerminalError})
			return "", llm.Usage{}, err
		}
		c.verifier = &verificationRun{policy: c.Verification, latest: map[string]verification.Evidence{}}
	}
	defer func() {
		if c.persistErr != nil {
			runErr = c.persistErr
			c.LastTerminalReason = TerminalError
			if !c.persistErrEmitted {
				c.emit(Event{Kind: EventError, Err: runErr, Text: text, TerminalReason: TerminalError})
			}
		}
	}()
	defer func() {
		if c.background != nil {
			c.settleBackgroundSubtasks(nil)
			c.addObservedUsage(&runUsage, c.background.usage)
		}
	}()

	steps, hasCap := c.EffectiveMaxSteps()
	guidanceState := c.newGuidanceTurn()
	msgs := append([]llm.Message{{Role: "system", Content: c.System + verificationInstructions(c.Verification)}}, history...)
	if guidanceState != nil {
		msgs = guidanceState.restoreHistory(msgs)
	}
	t := &taskRun{
		c:              c,
		ctx:            ctx,
		reviewIntent:   reviewIntent,
		guidance:       guidanceState,
		msgs:           msgs,
		warnOnDoomLoop: c.Headless && (c.ConfirmContinuation == nil || c.DenyInsteadOfPrompt),
	}

	c.progress = &turnProgress{ctx: ctx, jobs: make(map[string]bool)}
	defer func() { c.progress = nil }()
	if err := c.reconcileJobDeliveries(); err != nil {
		return t.fail(TerminalError, err)
	}
	if c.Exec != nil {
		for _, job := range c.Exec.Jobs() {
			if !job.Delivered() {
				t.pending = append(t.pending, pendingJob{callID: "", job: job})
			} else {
				c.progress.jobs[job.ID] = true
			}
		}
	}

	for step := 0; !hasCap || step < steps; step++ {
		canContinue := !hasCap || step+1 < steps
		t.receiveSteering(false, nil)
		t.msgs = c.collectBackgroundSubtasks(t.msgs)
		t.msgs, t.pending = c.collectFinishedJobs(t.msgs, t.pending)
		if c.persistErr != nil {
			return t.lastText, t.total, c.persistErr
		}
		if t.guidance != nil {
			t.msgs = t.guidance.refreshRoot(ctx, c, t.msgs)
		}
		if c.persistErr != nil {
			return t.lastText, t.total, c.persistErr
		}
		if err := t.maybeCompact(); err != nil {
			return t.lastText, t.total, err
		}

		result, apiMsgs, msgsAfterStep, err := c.streamTurnStep(ctx, t.msgs, t.guidance, &t.total)
		t.msgs = msgsAfterStep
		assistant, usage, attempts := result.assistant, result.usage, result.attempts
		if err != nil {
			wrapped := fmt.Errorf("step %d: %w", step+1, err)
			if attempts > 1 {
				wrapped = fmt.Errorf("step %d: %w (after %d attempts)", step+1, err, attempts)
			}
			if len(t.pending) > 0 {
				_, _ = c.drainPending(ctx, t.msgs, t.pending)
			}
			reason := TerminalError
			if ctx.Err() != nil {
				reason = TerminalAbort
			} else {
				t.lastText = stoppedReport(t.lastText, wrapped)
			}
			return t.fail(reason, wrapped)
		}

		var offeredGuidance map[llm.GuidanceCursor]bool
		if t.guidance != nil {
			t.guidance.unread = nil
			offeredGuidance = guidanceOffers(apiMsgs)
		}
		c.LastPromptTokens = usage.PromptTokens
		c.lastPromptEstimate = estimatePromptTokens(apiMsgs, c.Tools)
		t.lastText = assistant.Content

		beforeCollection := len(t.msgs)
		t.msgs, t.pending = c.collectFinishedJobs(t.msgs, t.pending)
		collectedAfterResponse := len(t.msgs) > beforeCollection
		if c.persistErr != nil {
			return t.lastText, t.total, c.persistErr
		}
		assistantIdx := len(t.msgs)
		t.msgs = append(t.msgs, assistant)
		if c.Session != nil {
			c.persist(assistant)
		}
		if c.persistErr != nil {
			return t.lastText, t.total, c.persistErr
		}
		if assistant.FinishReason == "length" || assistant.FinishReason == "max_tokens" || assistant.FinishReason == "incomplete" {
			return t.fail(TerminalOutputLimit, fmt.Errorf("model output stopped at its token limit (%s); response is incomplete", assistant.FinishReason))
		}
		if canContinue && t.receiveSteering(false, assistant.ToolCalls) {
			continue
		}
		if c.persistErr != nil {
			return t.lastText, t.total, c.persistErr
		}

		if len(assistant.ToolCalls) == 0 {
			done, breakToCap, err := t.settleNoToolCalls(assistant, canContinue, collectedAfterResponse)
			if done {
				return t.lastText, t.total, err
			}
			if breakToCap {
				break
			}
			continue
		}

		if handled, finished, err := t.waitPendingStop(assistant.ToolCalls); handled {
			if finished {
				return t.lastText, t.total, err
			}
			continue
		}

		for i := range assistant.ToolCalls {
			action, err := t.executeToolCall(&assistant, assistantIdx, i, offeredGuidance, canContinue)
			if action == toolAbortTurn {
				return t.lastText, t.total, err
			}
			if action == toolBreakBatch {
				break
			}
		}

		if ctx.Err() == nil {
			if stopped, err := t.drainIfBlocked(false); stopped {
				return t.lastText, t.total, err
			}
		}
	}

	return t.finishStepCap(steps)
}

// graceClosingInstruction formats the final user message appended for a grace
// call. Keeping closing instructions in the appended user message (rather than
// mutating msgs[0] or stripping c.Tools) preserves the live prompt KV cache.
func graceClosingInstruction(instruction string, isWorker bool) string {
	text := strings.TrimSpace(instruction)
	if isWorker {
		workerNote := "No tools are available for this final response. Answer concisely from the gathered context and return your findings to the parent."
		if text == "" {
			text = workerNote
		} else {
			text += "\n" + workerNote
		}
	}
	if !strings.Contains(strings.ToLower(text), "do not call") {
		if text == "" {
			text = "Do not call any tools; reply with final plain text only."
		} else {
			text += "\nDo not call any tools; reply with final plain text only."
		}
	} else {
		text += " Reply with final plain text only."
	}
	return text
}

// graceCall makes the one final wrap-up call after the step cap (or a blocked
// turn). It keeps msgs[0] and c.Tools immutable to preserve the warm prompt KV
// cache, instructs the model in the appended user message not to call tools,
// and never executes any tool calls returned in the response. It returns the
// model's final text, its usage, and the provider or local error. A nil error
// means the final text was accepted. The call runs under a 60-second timeout.
// The instruction is the caller's: the cap asks for a best final answer, the
// blocked turn for a summary of what was verified, what failed and what is
// left. A model rejection is returned intact so the investigation receipt can
// classify it.
func (c *Config) graceCall(ctx context.Context, msgs []llm.Message, instruction string, guidanceState *guidanceTurn) (string, llm.Usage, error) {
	if c.persistErr != nil {
		return "", llm.Usage{}, c.persistErr
	}
	// Bound grace calls to a single attempt (no retry amplification during wrap-up).
	prevAttempts := c.MaxLLMAttempts
	c.MaxLLMAttempts = 1
	defer func() { c.MaxLLMAttempts = prevAttempts }()
	graceCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	instructionMsg := llm.Message{Role: "user", Content: graceClosingInstruction(instruction, c.worker != nil)}
	graceMsgs := append(msgs[:len(msgs):len(msgs)], instructionMsg)
	var total llm.Usage
	if c.ContextLimit > 0 && c.contextTokens(c.promptView(graceMsgs), c.Tools) >= c.contextBudget() {
		compacted, u, err := c.compactInLoop(graceCtx, msgs, &checkpointPreparation{guidance: guidanceState, closing: &instructionMsg})
		c.addObservedUsage(&total, u)
		c.emit(Event{Kind: EventStepUsage, Usage: u})
		if err != nil {
			return "", total, err
		}
		graceMsgs = append(compacted, instructionMsg)
		if !c.checkpointContextFits(graceMsgs, c.Tools) {
			return "", total, errors.New("grace call does not fit the context budget")
		}
	}
	apiMsgs := c.promptView(graceMsgs)
	result, err := c.streamVisibleStep(graceCtx, apiMsgs, c.Tools)
	final, usage, spent := result.assistant, result.usage, result.spent
	c.addObservedUsage(&total, spent)
	if usage.PromptTokens > 0 {
		c.LastPromptTokens = usage.PromptTokens
		c.lastPromptEstimate = estimatePromptTokens(apiMsgs, c.Tools)
	}
	c.emit(Event{Kind: EventStepUsage, Usage: spent})
	if err != nil {
		return "", total, err
	}
	if strings.TrimSpace(final.Content) == "" || len(final.ToolCalls) > 0 || final.FinishReason == "length" || final.FinishReason == "max_tokens" || final.FinishReason == "incomplete" {
		return "", total, errors.New("grace call produced no final answer")
	}
	if c.Session != nil {
		c.persist(final)
		if c.persistErr != nil {
			return "", total, c.persistErr
		}
	}
	return final.Content, total, nil
}

// stoppedReport gives callers a usable failure report even if the last tool-call
// response contained only whitespace. It makes no claims about work verification.
func stoppedReport(lastText string, err error) string {
	if strings.TrimSpace(lastText) != "" {
		return lastText
	}
	return fmt.Sprintf("The turn stopped before a final response: %v.\nNo final verification report was produced; completed actions have not been rolled back. Check the current state before resuming.", err)
}

// blockedGracePrompt builds the blocked turn's grace instruction
// from the blocked error and the last failed observations, so the
// summary names what actually failed instead of guessing.
func blockedGracePrompt(blocked error, lastErrors []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The task was blocked: %v. ", blocked)
	if len(lastErrors) > 0 {
		b.WriteString("The last errors were:\n")
		for _, e := range lastErrors {
			fmt.Fprintf(&b, "- %s\n", e)
		}
	}
	b.WriteString("Give a short summary: what was verified or completed, what failed and why, and what is left to do. Do not call any more tools.")
	return b.String()
}

// recordLastError keeps the last few failed observations for the
// blocked-grace summary, newest last, each capped so the prompt
// stays small.
func recordLastError(errs *[]string, obs string) {
	*errs = append(*errs, truncate(obs, 500))
	if len(*errs) > 3 {
		*errs = (*errs)[len(*errs)-3:]
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return textutil.Prefix(s, n) + "…"
	}
	return s
}

// ResetSessionState clears guards and token accounting owned by one session.
func (c *Config) ResetSessionState() {
	c.doomLoop = nil
	c.LastPromptTokens = 0
	c.lastPromptEstimate = 0
	c.LastTerminalReason = ""
	c.LastTaskOutcome = ""
	c.verifier = nil
}

// storeAppend is the session write persist uses. Tests replace it to fail one record.
var storeAppend = func(s *session.Store, m llm.Message) error { return s.Append(m) }

// persist latches a storage failure. The loop stops before its next action;
// continuing without a durable tool-call record would make recovery unsafe.
func (c *Config) persist(m llm.Message) bool {
	if c.Session == nil {
		return false
	}
	if c.persistErr != nil {
		return false
	}
	if err := storeAppend(c.Session, m); err != nil {
		c.noteStorageErr(fmt.Errorf("save session: %w", err))
		return false
	}
	return true
}

func (c *Config) recordDeniedTool(msgs []llm.Message, tc llm.ToolCall, invID, outcomeSource, auditErr, obs string, toolErr error) []llm.Message {
	if c.Session != nil {
		_ = c.Session.Audit(tools.AuditEntry{
			ToolCallID:    tc.ID,
			InvocationID:  invID,
			TS:            time.Now(),
			Kind:          tools.AuditKindDenied,
			Tool:          tc.Function.Name,
			Args:          truncate(tc.Function.Arguments, 500),
			Decision:      tools.AuditDispositionDenied,
			Disposition:   tools.AuditDispositionDenied,
			OutcomeSource: outcomeSource,
			ExitCode:      -1,
			Error:         auditErr,
		})
	}
	c.emit(Event{Kind: EventToolEnd, ToolName: tc.Function.Name, ToolCallID: tc.ID, InvocationID: invID, ToolOutput: obs, ToolErr: toolErr})
	msgs = append(msgs, llm.Message{Role: "tool", Kind: notExecutedKind, Content: obs, ToolCallID: tc.ID, InvocationID: invID, ToolError: true})
	if c.Session != nil {
		c.persist(msgs[len(msgs)-1])
	}
	return msgs
}
