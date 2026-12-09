// Package rpc's server: one harness process speaking JSONL over stdio.
//
// Concurrency is deliberately boring: a reader goroutine decodes stdin
// and answers read-only queries (get_state, usage, jobs) immediately;
// everything that touches history or the session goes through one work
// queue, and a single agent goroutine runs one item at a time. The
// reader resolves dialogs, cancels turns, and handles queue edits
// immediately, even while the agent goroutine is busy.
//
// stdout carries protocol data only; diagnostics go to stderr.
package rpc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"minimalharness/internal/agent"
	"minimalharness/internal/app"
	"minimalharness/internal/approvalmode"
	"minimalharness/internal/config"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

const (
	protocolVersion    = 1
	maxQueue           = 64
	maxToolOutputChars = 32 * 1024
	maxReplayBytes     = 2 * maxOutputFrameBytes
	maxReplayEventSize = maxOutputFrameBytes - 4096 // leave room for the response envelope
	defaultDetachGrace = 5 * time.Second
	// deltaCoalesceAt is the ordinary-queue fill at which streaming deltas
	// start merging. deltaDropAt is the fill at which a merged delta that
	// still cannot be queued is dropped, with an output_gap, instead of
	// failing the connection.
	deltaCoalesceAt = 0.5
	deltaDropAt     = 0.85
)

var maxReplayEvents = 2048

// observeRPCServer, when set by tests, receives the server Run is about to
// serve. Production leaves it nil.
var observeRPCServer func(*Server)

// loadReplayHook is a test seam around the durable replay read, which must
// not hold writeMu. Production leaves it nil.
var loadReplayHook func()

// beforeWriteReplayPageHook is a test seam before writeReplayPage commits a
// sized replay page. Production leaves it nil.
var beforeWriteReplayPageHook func()

var (
	errAborted  = errors.New("turn aborted")
	errShutdown = errors.New("rpc server is shutting down")
)

// serverState is the read-only snapshot a GUI polls with get_state. It
// is refreshed by the agent goroutine after every work item, so the
// reader goroutine can answer without touching runner state.
type serverState struct {
	workspaceTrusted            bool
	streaming                   bool
	turns                       int
	sessionUsage                llm.Usage
	runUsage                    llm.Usage
	runCost                     float64
	runCostKnown                bool
	meteringAvailable           bool
	sessionUsageComplete        bool
	runUsageComplete            bool
	metering                    session.UsageTotals
	turnBudget                  *turnbudget.State
	currentCap                  turnbudget.State
	currentCapOK                bool
	sessionCost                 float64
	messages                    int
	sessionID                   string
	model, api, mode, root, fee string
	contextWindow, maxTokens    int
	maxSteps                    int
	ratesConfigured             bool
	// toolMode is the loop's tool mode ("default" or "plan").
	toolMode string
	// replayLog is durable-log health for this session: ok, capped, or failed.
	replayLog string
}

type eventOrigin struct{ turnID, requestID, stepID string }

type turnOutcome struct {
	text    string
	usage   llm.Usage
	err     error
	reason  agent.TerminalReason
	outcome agent.TaskOutcome
}

type approvalAnswer struct {
	approved bool
	err      error
}

type pendingApproval struct {
	ch  chan approvalAnswer
	req agent.ApprovalRequest
}

type continuationWait struct {
	ch  chan agent.ContinuationDecision
	err chan error
}

// questionAnswer is one question_request's reply, or the abort that
// cancelled it.
type questionAnswer struct {
	ans agent.QuestionAnswers
	err error
}

type workKind int

const (
	workPrompt workKind = iota
	workControl
)

type workItem struct {
	kind workKind
	req  Request
}

// Server owns one harness process's RPC conversation.
type Server struct {
	app    *app.App
	runner *app.Runner
	in     io.Reader
	out    io.Writer

	mu                sync.Mutex // guards state, never output I/O
	writeMu           sync.Mutex // orders frames, independent from state
	output            *protocolOutput
	outputFailed      bool
	sequence          uint64
	connectionID      string
	eventHistory      []replayEvent // replay history and its size, guarded by writeMu
	replayBytes       int
	evictedSeq        uint64 // highest event sequence evicted from eventHistory, guarded by writeMu
	replayLog         *replayLog
	replayLogID       string
	boundReplayID     string // last session this connection was bound to, even if the handle is closed
	replayRename      bool   // the current rebind follows a rename, which moves one file
	replayHealth      string // ok, capped, or failed; guarded by writeMu
	replayPaused      bool
	replayHold        [][]byte
	skippedSeqs       []uint64 // oversized events omitted individually, guarded by writeMu
	replayGaps        map[string]*replayGap
	pendingBoundaries map[string][][]byte
	replayHandoff     bool   // a switch marker was committed and the destination copy is not bound yet
	sealedDestination []byte // that destination copy; to_session is filled in when the id is known
	replayWG          sync.WaitGroup
	replayMu          sync.Mutex
	replayClosed      bool
	inputErr          error
	state             serverState

	// Coalesce high-frequency streaming deltas only when output is under backpressure.
	deltaPending bool
	deltaEvent   Event
	deltaBuf     strings.Builder
	deltaTimer   *time.Timer
	// gap is the omitted streaming run waiting for its output_gap marker.
	// The count and the origin are one value: a boundary must not be sent
	// until this marker is admitted ahead of it. Guarded by writeMu.
	gap *outputGap
	// heldOut is stdout backlog for frames already committed to the durable
	// log. A full queue or a dead connection does not drop the record. Guarded
	// by writeMu.
	heldOut    []wireFrame
	heldHead   int
	heldBytes  int
	heldTimer  *time.Timer
	outputDone bool // shutdown has finished the stdout catch-up; do not rearm
	// detachCancels is read without the server lock. The default keeps a
	// detached turn running. Tests and operators set it from
	// HARNESS_RPC_DETACH_CANCEL before Run.
	detachCancels atomic.Bool

	workMu        sync.Mutex // guards the work queue and its state
	work          []workItem
	workReady     *sync.Cond
	promptRunning bool // from dequeue until the turn settles
	closed        bool
	detached      bool // true when output failed and an active turn is finishing in grace window
	steeringTurn  string
	steeringQueue []string // selected prompt IDs, in selection order
	steeringClaim string   // currently being saved to the active turn

	done     chan struct{}
	doneOnce sync.Once

	approvals       map[string]pendingApproval
	approvalsMu     sync.Mutex
	apprSeq         int
	approvalTimeout time.Duration

	// continuations are the doom-loop guard's pending prompts, by
	// id, like approvals but on a separate channel: the question is
	// not a permission, so its answer is not an approval_response.
	continuations   map[string]continuationWait
	continuationsMu sync.Mutex
	contSeq         int

	// questions are the ask_user tool's pending structured
	// questions, by id — a third channel, again separate from
	// approvals: an answer is a selection, not a permission.
	questions   map[string]chan questionAnswer
	questionsMu sync.Mutex
	questSeq    int

	turnMu        sync.Mutex
	turnCtx       context.Context
	turnCancel    context.CancelFunc
	turnAborted   bool
	turnID        string
	turnRequestID string
	stepID        string

	// turnUsage / turnOutcome are agent-goroutine-only: the loop emits
	// events synchronously on the Run goroutine, and runTurn reads them
	// on the same goroutine after Handle returns.
	turnUsage         llm.Usage
	turnOutcome       *turnOutcome
	backgroundOrigins map[string]eventOrigin

	noticeMu        sync.Mutex
	readySent       bool
	preReadyNotices []Event
}

// Run serves RPC on in/out until the GUI quits or closes stdin. It
// returns nil on an orderly shutdown.
func Run(a *app.App, runner *app.Runner, in io.Reader, out io.Writer) error {
	s := &Server{
		app:           a,
		runner:        runner,
		in:            in,
		out:           out,
		done:          make(chan struct{}),
		approvals:     map[string]pendingApproval{},
		continuations: map[string]continuationWait{},
		questions:     map[string]chan questionAnswer{},
	}
	s.workReady = sync.NewCond(&s.workMu)
	return s.run()
}

func (s *Server) onOutputFailure() {
	s.mu.Lock()
	already := s.outputFailed
	s.outputFailed = true
	s.mu.Unlock()
	if already {
		return
	}
	// Stdout is gone, so this process cannot deliver another frame. The turn
	// itself keeps running unless HARNESS_RPC_DETACH_CANCEL=1. Pending dialogs
	// still fail: nobody on this connection can answer them. A later process
	// reads the durable log.
	s.detach()
	if c, ok := s.in.(io.Closer); ok {
		_ = c.Close()
	}
}

func (s *Server) run() (runErr error) {
	defer handleStdoutBrokenPipe(s.out)()
	if err := s.runner.RefreshUsage(); err != nil {
		return err
	}
	applyApprovalTimeout(s)
	s.detachCancels.Store(rpcDetachCancels())
	s.connectionID = rand.Text()
	s.boundReplayID = s.app.Store.ID
	if log, err := openReplayLog(s.app.Store.ID); err != nil {
		fmt.Fprintf(os.Stderr, "harness rpc replay log unavailable: %v\n", err)
		s.replayHealth = replayHealthFailed
	} else {
		s.replayLog = log
		s.replayLogID = s.app.Store.ID
		s.boundReplayID = s.app.Store.ID
		s.replayHealth = log.status()
	}
	defer func() {
		s.writeMu.Lock()
		s.recoverQueuedLogsLocked()
		if err := s.closeReplayLogLocked(); err != nil {
			runErr = errors.Join(runErr, err)
		}
		s.writeMu.Unlock()
	}()
	s.output = newProtocolOutputWithPolicy(s.out, s.onOutputFailure, rpcOutputPolicy())
	if observeRPCServer != nil {
		observeRPCServer(s)
	}
	s.app.SetOnEvent(s.onEvent)
	s.app.Cfg.Ask = s.ask
	s.app.Cfg.ConfirmContinuation = s.confirmContinuation
	s.app.Cfg.AskQuestion = s.askQuestion
	s.app.Cfg.ReceiveSteering = s.receiveSteering
	// A successful compaction (manual or automatic) is reported on
	// stdout so the GUI learns the history was replaced by a
	// summary; the CLI and TUI leave OnCompact nil and keep their
	// [compact] print.
	s.runner.OnCompact = func(messages, summaryTokens int) {
		s.writeEvent(Event{Type: "compacted", Messages: messages, SummaryTokens: summaryTokens})
	}
	s.refreshState()
	fmt.Fprintf(os.Stderr, "harness rpc ready: session %s (stdin/stdout JSONL)\n", s.app.Store.ID)
	if s.app.OrphanedJobsNotice != "" {
		fmt.Fprintln(os.Stderr, s.app.OrphanedJobsNotice)
	}
	readyMaxSteps := s.state.maxSteps
	s.writeEvent(Event{
		Type: "ready", Protocol: protocolVersion,
		Session: s.app.Store.ID, Model: s.app.Cfg.Client.Model, API: s.app.Cfg.Client.API,
		Mode: s.app.Cfg.ApprovalMode(), Root: s.app.Root,
		MaxSteps: &readyMaxSteps,
		Resumed:  s.app.ResumedMessage != "", Messages: len(s.app.History),
		ResumedMessage: s.app.ResumedMessage, RecoveredJobs: s.app.RecoveredJobs,
		RecoveryNotices: s.app.RecoveryNotices,
		OrphanedJobs:    s.app.OrphanedJobs, OrphanedJobsNotice: s.app.OrphanedJobsNotice,
		ReplayLog: s.replayLogHealth(),
	})
	if s.app.CostCapNotice != "" {
		fmt.Fprintln(os.Stderr, "notice: "+s.app.CostCapNotice)
		s.writeEvent(Event{Type: "notice", Text: s.app.CostCapNotice, Status: "info"})
	}
	s.noticeMu.Lock()
	s.readySent = true
	preReady := s.preReadyNotices
	s.preReadyNotices = nil
	s.noticeMu.Unlock()
	for _, ev := range preReady {
		s.writeEvent(ev)
	}
	s.emitPendingAppNotices()
	go s.readLoop()
	s.agentLoop()
	// Replays already accepted must queue their reply before the final drain.
	// A replay that finishes after outputDone cannot arm the hold timer, so its
	// response would be held and then discarded.
	s.finishReplays()
	s.writeMu.Lock()
	if s.gap != nil {
		s.commitGapLocked()
	}
	s.flushDeltaLocked()
	drainErr := s.drainHeldLocked()
	s.outputDone = true
	s.writeMu.Unlock()
	s.doneOnce.Do(func() { close(s.done) })
	if c, ok := s.in.(io.Closer); ok {
		_ = c.Close()
	}
	closeErr := s.app.Close()
	outputErr := s.output.finish()
	s.mu.Lock()
	inputErr := s.inputErr
	s.mu.Unlock()
	return errors.Join(closeErr, outputErr, inputErr, drainErr)
}

type replayOmission struct {
	seq  uint64
	conn string
}

type replayGap struct {
	payload []byte
	items   []replayOmission
	seen    map[replayOmission]bool
}

func (g *replayGap) isSingleRetry(data []byte) bool {
	return g != nil && len(g.items) <= 1 && len(g.payload) > 0 && bytes.Equal(g.payload, data)
}

type replayPendingView struct {
	sessionFailed bool
	connSeen      bool
	seqs          []uint64
}

func (s *Server) startReplay(req Request) {
	s.startAsyncQuery(func() { s.handleReplay(req) })
}

func (s *Server) startAsyncQuery(fn func()) {
	s.replayMu.Lock()
	if s.replayClosed {
		s.replayMu.Unlock()
		return
	}
	s.replayWG.Add(1)
	s.replayMu.Unlock()
	go func() {
		defer s.replayWG.Done()
		fn()
	}()
}

func (s *Server) finishReplays() {
	s.replayMu.Lock()
	s.replayClosed = true
	s.replayMu.Unlock()
	s.replayWG.Wait()
}

// readLoop decodes stdin lines (LF only) until EOF, then shuts down.
func (s *Server) readLoop() {
	sc := bufio.NewScanner(s.in)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		if s.isDone() {
			return
		}
		s.handleLine(sc.Text())
	}
	if err := sc.Err(); err != nil && !s.isDone() && !s.isDetached() {
		s.mu.Lock()
		s.inputErr = fmt.Errorf("read rpc request: %w", err)
		s.mu.Unlock()
		s.writeEvent(Event{Type: "error", Error: "rpc request exceeds the size limit or input failed"})
	}
	if s.isDetached() {
		<-s.done
		return
	}
	s.shutdown()
}

func (s *Server) handleLine(line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	req, err := decodeRequest(line)
	if err != nil {
		s.writeEvent(Event{Type: "error", Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}
	switch req.Type {
	case "approval_response":
		s.handleApprovalResponse(req)
	case "continuation_response":
		s.handleContinuationResponse(req)
	case "question_response":
		s.handleQuestionResponse(req)
	case "abort":
		s.handleAbort(req)
	case "cancel_subtask":
		if req.InvocationID == "" {
			s.respond(req, nil, fmt.Errorf("cancel_subtask requires invocation_id"))
			return
		}
		s.respond(req, map[string]any{"cancelled": s.app.Cfg.CancelSubtask(req.InvocationID)}, nil)
	case "get_state", "usage", "jobs", "list_sessions", "list_plugins", "list_models", "list_skills", "history":
		s.handleQuery(req)
	case "list_connections":
		s.startAsyncQuery(func() { s.handleListConnections(req) })
	case "replay":
		s.startReplay(req)
	case "prompt":
		s.handlePrompt(req)
	case "clear_queue":
		s.handleClearQueue(req)
	case "steer_prompt":
		s.handleSteerPrompt(req)
	case "set_approval_mode":
		s.handleSetApprovalMode(req)
	case "clear", "compact", "new_session", "skill", "quit", "attach_image", "attach_file", "list_pending_files", "set_model", "rename_session", "resume_session", "steal_session", "delete_session", "set_tool_mode", "rollback", "prune_artifacts", "stop_job", "command":
		s.enqueue(req, workControl)
	default:
		s.respond(req, nil, fmt.Errorf("unknown request type %q", req.Type))
	}
}

// handlePrompt enqueues a task. A known slash line ("/usage", "/jobs",
// "/clear", "/compact", "/skill:<name>", "/quit") behaves as the
// matching control request, exactly like the REPL; any other line,
// including an unknown "/foo", is a task for the model. The response
// says whether the turn started at once or queued behind one.
func (s *Server) handlePrompt(req Request) {
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		s.respond(req, nil, errors.New("prompt message is empty"))
		return
	}
	if typ, arg := slashRequest(req.Message); typ != "" {
		ctrl := Request{ID: req.ID, Type: typ, Name: arg}
		if typ == "attach_image" || typ == "attach_file" {
			ctrl = Request{ID: req.ID, Type: typ, Path: arg}
		}
		if typ == "set_model" {
			prov, mdl := app.SplitModelArg(arg)
			ctrl = Request{ID: req.ID, Type: typ, Provider: prov, Model: mdl}
		}
		if typ == "set_approval_mode" {
			ctrl.Mode = arg
		}
		if typ == "resume_session" || typ == "steal_session" {
			ctrl = Request{ID: req.ID, Type: typ, Session: arg}
		}
		if typ == "stop_job" {
			if strings.TrimSpace(arg) == "" {
				s.respond(req, nil, fmt.Errorf("stop_job needs a job id"))
				return
			}
			ctrl = Request{ID: req.ID, Type: typ, JobID: arg}
		}
		if typ == "rollback" {
			n := 1
			if arg != "" {
				if v, err := strconv.Atoi(arg); err != nil || v <= 0 {
					s.respond(req, nil, fmt.Errorf("rollback needs a positive turn count"))
					return
				} else {
					n = v
				}
			}
			ctrl = Request{ID: req.ID, Type: typ, Count: n}
		}
		if typ == "rename_session" {
			parts := strings.Fields(arg)
			if len(parts) == 2 {
				ctrl = Request{ID: req.ID, Type: typ, Name: parts[0], New: parts[1]}
			}
		}
		if typ == "usage" || typ == "jobs" || typ == "list_sessions" || typ == "list_plugins" || typ == "get_state" {
			// Read-only: answer at once, like the request of the same name.
			s.handleQuery(ctrl)
			return
		}
		if typ == "set_approval_mode" {
			s.handleSetApprovalMode(ctrl)
			return
		}
		s.enqueue(ctrl, workControl)
		return
	}
	// A plugin command ("/plan", "/execute", ...) behaves as the
	// matching control request, exactly like the REPL; any other
	// line is a task for the model.
	if name, args, ok := app.ParsePluginCommand(req.Message); ok && s.app.Plugins != nil && s.app.Plugins.HasCommand(name) {
		s.enqueue(Request{ID: req.ID, Type: "command", Name: name, Message: args}, workControl)
		return
	}
	req.TurnID = rand.Text()
	accepted := make(chan struct{})
	req.accepted = accepted
	s.enqueue(req, workPrompt)
	close(accepted)
}

// slashRequest maps a REPL slash line to the RPC request type it
// behaves as, or "" when the line is a task for the model.
func slashRequest(line string) (typ, arg string) {
	switch {
	case line == "/quit" || line == "/exit":
		return "quit", ""
	case line == "/prune-artifacts":
		return "prune_artifacts", ""
	case line == "/usage":
		return "usage", ""
	case line == "/jobs":
		return "jobs", ""
	case line == "/clear":
		return "clear", ""
	case line == "/compact":
		return "compact", ""
	case strings.HasPrefix(line, "/skill:"):
		return "skill", strings.TrimPrefix(line, "/skill:")
	case line == "/image" || strings.HasPrefix(line, "/image "):
		return "attach_image", strings.TrimSpace(strings.TrimPrefix(line, "/image"))
	case line == "/attach":
		return "list_pending_files", ""
	case strings.HasPrefix(line, "/attach "):
		return "attach_file", strings.TrimSpace(strings.TrimPrefix(line, "/attach"))
	case line == "/model" || strings.HasPrefix(line, "/model "):
		return "set_model", strings.TrimSpace(strings.TrimPrefix(line, "/model"))
	case line == "/permissions":
		return "get_state", ""
	case strings.HasPrefix(line, "/permissions "):
		return "set_approval_mode", strings.TrimSpace(strings.TrimPrefix(line, "/permissions"))
	case line == "/sessions":
		return "list_sessions", ""
	case line == "/plugins":
		return "list_plugins", ""
	case line == "/resume" || strings.HasPrefix(line, "/resume "):
		return "resume_session", strings.TrimSpace(strings.TrimPrefix(line, "/resume"))
	case line == "/steal" || strings.HasPrefix(line, "/steal "):
		return "steal_session", strings.TrimSpace(strings.TrimPrefix(line, "/steal"))
	case line == "/rollback" || strings.HasPrefix(line, "/rollback "):
		return "rollback", strings.TrimSpace(strings.TrimPrefix(line, "/rollback"))
	case line == "/rename" || strings.HasPrefix(line, "/rename "):
		return "rename_session", strings.TrimSpace(strings.TrimPrefix(line, "/rename"))
	default:
		if arg, matched := app.ParseJobsStopArg(line); matched {
			return "stop_job", arg
		}
		return "", ""
	}
}

// enqueue acknowledges prompts immediately. Control requests receive their
// response from the agent goroutine, after the control has run.
func (s *Server) enqueue(req Request, kind workKind) {
	s.workMu.Lock()
	if s.closed {
		s.workMu.Unlock()
		s.respond(req, nil, errShutdown)
		return
	}
	if len(s.work) == maxQueue {
		s.workMu.Unlock()
		s.respond(req, nil, errors.New("prompt queue is full"))
		return
	}
	disposition := "started"
	if s.promptRunning || len(s.work) > 0 {
		disposition = "queued"
	}
	s.work = append(s.work, workItem{kind: kind, req: req})
	s.workReady.Signal()
	s.workMu.Unlock()
	if kind == workPrompt {
		s.respond(req, map[string]any{"disposition": disposition, "turn_id": req.TurnID}, nil)
	}
}

func (s *Server) scopedRequestID(prefix string, seq int) string {
	scope := s.connectionID
	if scope == "" {
		scope = rand.Text()
	}
	return fmt.Sprintf("%s-%s-%d", prefix, scope, seq)
}

func (s *Server) checkResponseConnection(req Request, kind, id string) error {
	if req.ConnectionID != "" && req.ConnectionID != s.connectionID {
		return fmt.Errorf("%s id %q belongs to connection %q, not current connection %q", kind, id, req.ConnectionID, s.connectionID)
	}
	return nil
}

func popPending[T any](mu *sync.Mutex, pending *map[string]T, id string) (T, bool) {
	mu.Lock()
	defer mu.Unlock()
	val, ok := (*pending)[id]
	if ok {
		delete(*pending, id)
	}
	return val, ok
}

func (s *Server) handleApprovalResponse(req Request) {
	if err := s.checkResponseConnection(req, "approval", req.ApprovalID); err != nil {
		s.respond(req, nil, err)
		return
	}
	pending, ok := popPending(&s.approvalsMu, &s.approvals, req.ApprovalID)
	if !ok {
		s.respond(req, nil, fmt.Errorf("unknown approval id %q", req.ApprovalID))
		return
	}
	select {
	case pending.ch <- approvalAnswer{approved: req.Approved}:
	default:
	}
	s.respond(req, map[string]any{"ok": true}, nil)
}

// handleSetApprovalMode runs on the reader goroutine so mode switches take
// effect immediately without waiting behind a running turn or blocked dialog.
func (s *Server) handleSetApprovalMode(req Request) {
	s.approvalsMu.Lock()
	if err := s.app.SetApprovalMode(req.Mode); err != nil {
		s.approvalsMu.Unlock()
		s.respond(req, nil, err)
		return
	}
	s.mu.Lock()
	s.state.mode = req.Mode
	s.mu.Unlock()
	if req.Mode == approvalmode.FullAccess || req.Mode == approvalmode.Auto {
		for id, pending := range s.approvals {
			if !s.app.Cfg.ApprovalRequired(req.Mode, pending.req) {
				delete(s.approvals, id)
				select {
				case pending.ch <- approvalAnswer{approved: true}:
				default:
				}
			}
		}
	}
	s.approvalsMu.Unlock()
	s.respond(req, map[string]any{"mode": req.Mode}, nil)
}

// handleAbort cancels the running turn (if any) and fails approvals
// waiting on a dialog: the loop blocks in ask(), which no context
// cancellation can reach, so the approval must be failed directly.
func (s *Server) handleAbort(req Request) {
	var execRef *tools.Executor
	if s.app != nil && s.app.Cfg != nil {
		execRef = s.app.Cfg.Exec
	}
	s.turnMu.Lock()
	cancel := s.turnCancel
	if cancel != nil {
		s.turnAborted = true
		s.closeSteering()
		cancel()
	}
	s.failApprovals(errAborted)
	s.failContinuations(errAborted)
	s.failQuestions(errAborted)
	var stopJobs func()
	if execRef != nil {
		// Advance the abort generation and snapshot currently active jobs while
		// holding turnMu so a queued turn starting immediately after Unlock cannot
		// have its newly registered background work cancelled.
		stopJobs = execRef.PrepareSessionCancel()
	}
	// Keep the next queued runTurn from registering new waiters until every
	// waiter owned by the cancelled turn has been detached.
	s.turnMu.Unlock()
	if stopJobs != nil {
		stopJobs()
	}
	s.respond(req, map[string]any{"aborted": cancel != nil}, nil)
}

// handleClearQueue drops queued prompts at once, from the reader
// goroutine. It must run here, not as a work item: a queued control
// item would run first if clear_queue itself waited in the FIFO,
// and by then the queued prompt it was meant to drop has already
// started. The running turn is unaffected (send
// clear_queue first, then abort).
func (s *Server) handleClearQueue(req Request) {
	s.workMu.Lock()
	before := len(s.work)
	// Steering already in progress has its own copy. Remove its queued copy
	// too so a failed delivery can't start another turn after clear_queue.
	s.work = slices.DeleteFunc(s.work, func(item workItem) bool { return item.kind == workPrompt })
	s.steeringQueue = nil
	cleared := before - len(s.work)
	s.workMu.Unlock()
	s.respond(req, map[string]any{"cleared": cleared}, nil)
}

func (s *Server) failApprovals(err error) {
	s.approvalsMu.Lock()
	pending := s.approvals
	s.approvals = map[string]pendingApproval{}
	s.approvalsMu.Unlock()
	for _, item := range pending {
		select {
		case item.ch <- approvalAnswer{err: err}:
		default:
		}
	}
}

func (s *Server) handleQuery(req Request) {
	s.mu.Lock()
	st := s.state
	s.mu.Unlock()
	switch req.Type {
	case "get_state":
		s.workMu.Lock()
		queued := len(s.work)
		s.workMu.Unlock()
		data := map[string]any{
			"session": st.sessionID, "model": st.model, "api": st.api,
			"mode": st.mode, "tool_mode": st.toolMode, "root": st.root, "streaming": st.streaming,
			"workspace_trusted": st.workspaceTrusted,
			"queued":            queued, "messages": st.messages, "turns": st.turns,
			"metering_available":         st.meteringAvailable,
			"session_usage_complete":     st.sessionUsageComplete,
			"current_run_usage_complete": st.runUsageComplete,
			"budget":                     budgetStatus(st),
			// The effective window and output cap for the current
			// model (Setup/SwitchModel resolved flag/env/model/
			// config/default), so the GUI can meter context against
			// the limit the compact trigger uses.
			"context_window": st.contextWindow, "max_tokens": st.maxTokens,
			"max_steps":  st.maxSteps,
			"replay_log": s.replayLogHealth(),
		}
		if st.meteringAvailable {
			data["total_tokens"] = st.sessionUsage.TotalTokens
		}
		s.respond(req, data, nil)
	case "usage":
		s.mu.Lock()
		st := s.state
		s.mu.Unlock()
		data := map[string]any{
			"metering_available":         st.meteringAvailable,
			"session_usage_complete":     st.sessionUsageComplete,
			"current_run_usage_complete": st.runUsageComplete,
			"current_run":                usageJSON(st.runUsage),
			"budget":                     budgetStatus(st),
			"fee":                        s.feeLabel(), "turns": st.turns,
		}
		if st.meteringAvailable {
			data["session"] = usageJSON(st.sessionUsage)
			data["metering"] = st.metering
		}
		if st.runCostKnown {
			data["current_run_cost_usd"] = st.runCost
		}
		if st.meteringAvailable && st.metering.CostComplete() && (st.metering.Attempts > 0 || st.ratesConfigured) {
			c := st.sessionCost
			data["cost_usd"] = &c
		}
		s.respond(req, data, nil)
	case "jobs":
		orphans, notice := s.app.RefreshOrphanedJobs()
		resp := map[string]any{"jobs": s.jobsList()}
		if len(orphans) > 0 {
			resp["orphaned_jobs"] = orphans
			resp["orphaned_jobs_notice"] = notice
		}
		s.respond(req, resp, nil)
	case "list_sessions":
		list, err := session.List()
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		rows := make([]map[string]any, 0, len(list))
		for _, info := range list {
			rows = append(rows, map[string]any{
				"id": info.ID, "messages": info.Messages,
				"modified": info.Modified.Format(time.RFC3339), "preview": info.Preview,
				"current": info.ID == st.sessionID,
			})
		}
		s.respond(req, map[string]any{"sessions": rows}, nil)
	case "list_plugins":
		s.respond(req, map[string]any{"plugins": s.pluginsList()}, nil)
	case "list_models":
		s.respond(req, map[string]any{"providers": s.modelsList()}, nil)
	case "list_skills":
		s.respond(req, map[string]any{"skills": s.skillsList()}, nil)
	case "history":
		id := req.Session
		if id == "" {
			id = st.sessionID
		}
		if err := session.ValidateSessionID(id); err != nil {
			s.respond(req, nil, err)
			return
		}
		msgs, err := session.Load(id)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		if msgs == nil {
			msgs = []llm.Message{}
		}
		s.respond(req, map[string]any{"session": id, "messages": msgs}, nil)
	case "list_connections":
		s.handleListConnections(req)
	case "replay":
		s.handleReplay(req)
	}
}

type replayEvent struct {
	sequence uint64
	data     []byte
	critical bool
}

type replayPage struct {
	ConnectionID           string            `json:"connection_id"`
	Session                string            `json:"session,omitempty"`
	LatestSequence         uint64            `json:"latest_sequence"`
	OldestSequence         uint64            `json:"oldest_sequence"`
	NextAfterSequence      uint64            `json:"next_after_sequence"`
	Truncated              bool              `json:"truncated"`
	HasMore                bool              `json:"has_more"`
	OutputOpen             bool              `json:"output_open"`
	ReplayLog              string            `json:"replay_log,omitempty"`
	StreamTailMayBeMissing bool              `json:"stream_tail_may_be_missing,omitempty"`
	SkippedSequences       []uint64          `json:"skipped_sequences,omitempty"`
	Events                 []json.RawMessage `json:"events"`
	PendingApprovals       []string          `json:"pending_approvals"`
}

func (s *Server) handleReplay(req Request) {
	s.approvalsMu.Lock()
	pendingApprovals := make([]string, 0, len(s.approvals))
	for id := range s.approvals {
		pendingApprovals = append(pendingApprovals, id)
	}
	s.approvalsMu.Unlock()
	slices.Sort(pendingApprovals)

	connectionID := req.ConnectionID

	// Snapshot the live buffer under writeMu, then parse a durable file without
	// that lock. Stdin (abort, approval_response) must not wait on a 64 MiB read.
	s.writeMu.Lock()
	s.flushDeltaLocked()
	s.mu.Lock()
	liveSession := s.state.sessionID
	s.mu.Unlock()
	if connectionID == "" {
		connectionID = s.connectionID
	}
	sessionID := req.ResumeSession
	if sessionID == "" {
		sessionID = liveSession
	}
	history, evicted, skipped, capAt, durable, replayLog, err := s.replaySourcePrepareLocked(sessionID, connectionID, liveSession)
	pending := s.pendingViewLocked(sessionID, connectionID)
	liveSequence := s.sequence
	outputOpen := s.outputOpen()
	s.writeMu.Unlock()
	if err == nil && durable {
		if loadReplayHook != nil {
			loadReplayHook()
		}
		var fileHealth string
		history, evicted, capAt, skipped, fileHealth, err = loadReplayLogChecked(sessionID, connectionID)
		pendingApprovals = []string{}
		// A connection that exists only in the pending snapshot still gets a page
		// when the file cannot be read or does not know that connection yet.
		if err != nil && pending.connSeen {
			err = nil
			history = nil
			evicted = 0
			capAt = 0
			skipped = nil
			fileHealth = replayHealthFailed
		}
		if fileHealth != "" && replayLog == "" {
			replayLog = fileHealth
		}
		if pending.sessionFailed {
			replayLog = replayHealthFailed
		}
		for _, seq := range pending.seqs {
			if !slices.Contains(skipped, seq) {
				skipped = append(skipped, seq)
			}
			if seq > evicted {
				evicted = seq
			}
		}
	}
	if err != nil {
		s.respond(req, nil, err)
		return
	}
	slices.Sort(skipped)
	if durable && len(skipped) > 0 {
		// A record whose final sync failed can still be visible in the OS
		// cache alongside its omission marker. Report each cursor once.
		skipped = slices.Compact(skipped)
		history = slices.DeleteFunc(history, func(ev replayEvent) bool {
			_, omitted := slices.BinarySearch(skipped, ev.sequence)
			return omitted
		})
	}
	var skippedAfter []uint64
	for _, seq := range skipped {
		if seq > req.AfterSequence {
			skippedAfter = append(skippedAfter, seq)
		}
	}
	page := replayPage{
		ConnectionID: connectionID, Session: sessionID, LatestSequence: liveSequence,
		NextAfterSequence: math.MaxUint64, Truncated: req.AfterSequence < evicted || capCovers(req.AfterSequence, capAt),
		OutputOpen:             outputOpen,
		ReplayLog:              replayLog,
		StreamTailMayBeMissing: durable,
		Events:                 []json.RawMessage{}, PendingApprovals: pendingApprovals,
	}
	if durable {
		var latest uint64
		for _, ev := range history {
			if ev.sequence > latest {
				latest = ev.sequence
			}
		}
		for _, seq := range skipped {
			if seq > latest {
				latest = seq
			}
		}
		if evicted > latest {
			latest = evicted
		}
		if capAt > latest {
			latest = capAt
		}
		page.LatestSequence = latest
		page.ReplayLog = replayLog
	}
	if len(history) > 0 {
		page.OldestSequence = history[0].sequence
	}
	page.NextAfterSequence = req.AfterSequence
	var rest []replayEvent
	for _, ev := range history {
		if ev.sequence > req.AfterSequence {
			rest = append(rest, ev)
		}
	}
	pager := replayPager{
		server:       s,
		req:          req,
		basePage:     page,
		rest:         rest,
		skippedAfter: skippedAfter,
		terminalNext: max(req.AfterSequence, page.LatestSequence),
		capAt:        capAt,
	}
	const maxWireAttempts = 4
	for attempt := 0; attempt < maxWireAttempts; attempt++ {
		candidatePage := pager.basePage
		failedSeq, hasFailed, ok := pager.populate(&candidatePage)
		if !ok {
			pager.respondCannotFit(candidatePage, failedSeq, hasFailed)
			return
		}
		if capAt > 0 && candidatePage.NextAfterSequence >= capAt {
			candidatePage.Truncated = true
		}
		// A page is admitted only when it fits the frame cap and the bytes still
		// available to a response. A page that does not fit is not sent and does
		// not detach the connection. The error goes out on the reserved path, so
		// a queue full of deltas cannot swallow it.
		if beforeWriteReplayPageHook != nil {
			beforeWriteReplayPageHook()
		}
		err := s.writeReplayPage(req, candidatePage)
		if err == nil {
			return
		}
		if !errors.Is(err, errReplayFrameLimit) {
			s.respond(req, nil, err)
			return
		}
	}
	probe := pager.basePage
	if pager.trySingleItem(&probe, 0, 0) {
		if capAt > 0 && probe.NextAfterSequence >= capAt {
			probe.Truncated = true
		}
		if err := s.writeReplayPage(req, probe); err == nil {
			return
		} else if !errors.Is(err, errReplayFrameLimit) {
			s.respond(req, nil, err)
			return
		}
		// The first item fits the frame limit at the current wire sequence, so
		// concurrent sequence churn rather than an oversized item prevented sending.
		s.respond(req, nil, errReplayDeferred)
		return
	}
	seq, okSeq := pager.firstUnreported(0, 0)
	pager.respondCannotFit(pager.basePage, seq, okSeq)
}

type replayPager struct {
	server       *Server
	req          Request
	basePage     replayPage
	rest         []replayEvent
	skippedAfter []uint64
	terminalNext uint64
	capAt        uint64
}

func (p *replayPager) firstUnreported(ei, si int) (uint64, bool) {
	if ei < len(p.rest) && (si >= len(p.skippedAfter) || p.rest[ei].sequence <= p.skippedAfter[si]) {
		return p.rest[ei].sequence, true
	}
	if si < len(p.skippedAfter) {
		return p.skippedAfter[si], true
	}
	return 0, false
}

func (p *replayPager) trySingleItem(page *replayPage, ei, si int) bool {
	seq, ok := p.firstUnreported(ei, si)
	if !ok {
		return false
	}
	hasMoreAfter := (ei < len(p.rest) && p.rest[len(p.rest)-1].sequence > seq) ||
		(si < len(p.skippedAfter) && p.skippedAfter[len(p.skippedAfter)-1] > seq)
	cand := *page
	cand.Events = []json.RawMessage{}
	cand.SkippedSequences = nil
	if ei < len(p.rest) && (si >= len(p.skippedAfter) || p.rest[ei].sequence <= p.skippedAfter[si]) {
		cand.Events = []json.RawMessage{json.RawMessage(p.rest[ei].data)}
	} else {
		cand.SkippedSequences = []uint64{seq}
	}
	if !hasMoreAfter {
		term := cand
		term.HasMore = false
		term.NextAfterSequence = p.terminalNext
		if p.server.responseDataFitsWire(p.req, term) {
			*page = term
			return true
		}
	}
	cand.HasMore = true
	cand.NextAfterSequence = seq
	if p.server.responseDataFitsWire(p.req, cand) {
		*page = cand
		return true
	}
	return false
}

func (p *replayPager) populate(page *replayPage) (uint64, bool, bool) {
	// Fast path: if all remaining skipped sequences fit alongside at least the
	// first unread event (or in the terminal envelope when no unread events remain),
	// keep them on the page.
	allSkippedFits := len(p.skippedAfter) == 0
	if !allSkippedFits {
		probe := *page
		probe.SkippedSequences = p.skippedAfter
		probe.Events = []json.RawMessage{}
		probe.HasMore = len(p.rest) > 0
		probe.NextAfterSequence = p.terminalNext
		if len(p.rest) > 0 {
			probe.Events = []json.RawMessage{json.RawMessage(p.rest[0].data)}
			if len(p.rest) > 1 {
				probe.NextAfterSequence = p.rest[0].sequence
			}
		}
		if p.server.responseDataFitsWire(p.req, probe) {
			allSkippedFits = true
		}
	}

	if allSkippedFits {
		seq, hasSeq, ok := p.populateFastPath(page)
		if ok || len(p.skippedAfter) == 0 {
			return seq, hasSeq, ok
		}
		// Fall back to merged paging without skippedAfter blocking rest[0].
		page.SkippedSequences = nil
		page.Events = []json.RawMessage{}
		page.HasMore = false
		page.NextAfterSequence = p.req.AfterSequence
	}
	return p.populateMergedPath(page)
}

func (p *replayPager) populateFastPath(page *replayPage) (uint64, bool, bool) {
	page.SkippedSequences = p.skippedAfter
	// Size the page from the encoded envelope plus each event's bytes. Encoding
	// the whole page once per event copies hundreds of megabytes on a long log.
	empty := *page
	empty.Events = []json.RawMessage{}
	empty.HasMore = true
	empty.NextAfterSequence = p.req.AfterSequence
	envelope, envErr := encodeLine(Response{ID: p.req.ID, Type: "response", Sequence: math.MaxUint64, Data: empty})
	if envErr != nil {
		seq, hasSeq := p.firstUnreported(0, 0)
		return seq, hasSeq, false
	}
	// The empty page already contains "events":[]. Event bytes replace the
	// brackets' interior. has_more false is one byte longer than true.
	interior := maxOutputFrameBytes - (len(envelope) - 2) - 1
	if interior < 0 {
		interior = 0
	}
	used := 0
	for i, ev := range p.rest {
		extra := len(ev.data)
		if len(page.Events) > 0 {
			extra++
		}
		if used+extra > interior {
			page.HasMore = true
			break
		}
		page.Events = append(page.Events, json.RawMessage(ev.data))
		page.NextAfterSequence = ev.sequence
		page.HasMore = i < len(p.rest)-1
		used += extra
	}
	for len(page.Events) > 0 && !replayPageFits(p.req, *page) {
		page.Events = page.Events[:len(page.Events)-1]
		page.HasMore = true
		if n := len(page.Events); n > 0 {
			page.NextAfterSequence = p.rest[n-1].sequence
		} else {
			page.NextAfterSequence = p.req.AfterSequence
		}
	}
	if page.HasMore && len(page.Events) == 0 {
		if len(p.skippedAfter) == 0 && p.trySingleItem(page, 0, 0) {
			return 0, false, true
		}
		seq, hasSeq := p.firstUnreported(0, 0)
		return seq, hasSeq, false
	}
	if !page.HasMore {
		if p.terminalNext > page.NextAfterSequence {
			candidate := *page
			candidate.NextAfterSequence = p.terminalNext
			if p.server.responseDataFitsWire(p.req, candidate) {
				*page = candidate
			} else if len(page.Events) > 0 {
				// Preserve the fitting events and let the next replay advance
				// through the remaining snapshot cursor without skipping an event.
				page.HasMore = true
			} else {
				page.NextAfterSequence = p.terminalNext
			}
		} else {
			page.NextAfterSequence = p.terminalNext
		}
	}
	if !p.server.responseDataFitsWire(p.req, *page) {
		seq, hasSeq := p.firstUnreported(0, 0)
		return seq, hasSeq, false
	}
	return 0, false, true
}

func (p *replayPager) populateMergedPath(page *replayPage) (uint64, bool, bool) {
	// Merged paging path: interleave retained events and skipped sequences in
	// sequence order, budgeting for the continuation cursor and has_more=true
	// so terminal field growth never forces a fitting item to be skipped.
	base := *page
	base.SkippedSequences = nil
	base.Events = []json.RawMessage{}
	base.HasMore = true
	base.NextAfterSequence = p.req.AfterSequence
	baseEnvelope, baseErr := encodeLine(Response{ID: p.req.ID, Type: "response", Sequence: math.MaxUint64, Data: base})
	if baseErr != nil {
		seq, hasSeq := p.firstUnreported(0, 0)
		return seq, hasSeq, false
	}
	if len(baseEnvelope) > maxOutputFrameBytes {
		if p.server.responseDataFitsWire(p.req, base) {
			wireLine, err := p.server.encodeWithWireSeq(p.req, base)
			if err != nil {
				seq, hasSeq := p.firstUnreported(0, 0)
				return seq, hasSeq, false
			}
			baseEnvelope = wireLine
		} else {
			seq, hasSeq := p.firstUnreported(0, 0)
			return seq, hasSeq, false
		}
	}
	var numBuf [32]byte
	reqCursorDigits := len(strconv.AppendUint(numBuf[:0], p.req.AfterSequence, 10))
	usedBytes := len(baseEnvelope)
	ei, si := 0, 0
	lastCursor := p.req.AfterSequence
	type mergedEntry struct {
		isEvent    bool
		prevCursor uint64
	}
	var added []mergedEntry
	for ei < len(p.rest) || si < len(p.skippedAfter) {
		takeEvent := si >= len(p.skippedAfter) || (ei < len(p.rest) && p.rest[ei].sequence <= p.skippedAfter[si])
		if takeEvent {
			ev := p.rest[ei]
			extra := len(ev.data)
			if len(page.Events) > 0 {
				extra++
			}
			newCursor := lastCursor
			if si >= len(p.skippedAfter) || p.skippedAfter[si] > ev.sequence {
				newCursor = ev.sequence
			}
			cursorGrowth := len(strconv.AppendUint(numBuf[:0], newCursor, 10)) - reqCursorDigits
			if usedBytes+extra+cursorGrowth > maxOutputFrameBytes {
				break
			}
			added = append(added, mergedEntry{isEvent: true, prevCursor: lastCursor})
			page.Events = append(page.Events, json.RawMessage(ev.data))
			usedBytes += extra
			lastCursor = newCursor
			ei++
		} else {
			seq := p.skippedAfter[si]
			digits := len(strconv.AppendUint(numBuf[:0], seq, 10))
			extra := digits
			if len(page.SkippedSequences) == 0 {
				extra += len(`,"skipped_sequences":[]`)
			} else {
				extra++
			}
			cursorGrowth := digits - reqCursorDigits
			if usedBytes+extra+cursorGrowth > maxOutputFrameBytes {
				// Avoid splitting a synthetic tie where an event at seq fit
				// but its matching skipped entry did not.
				if ei > 0 && p.rest[ei-1].sequence == seq {
					ei--
					page.Events = page.Events[:len(page.Events)-1]
					lastCursor = added[len(added)-1].prevCursor
					added = added[:len(added)-1]
				}
				break
			}
			added = append(added, mergedEntry{isEvent: false, prevCursor: lastCursor})
			page.SkippedSequences = append(page.SkippedSequences, seq)
			usedBytes += extra
			lastCursor = seq
			si++
		}
	}
	page.HasMore = ei < len(p.rest) || si < len(p.skippedAfter)
	if page.HasMore {
		if len(page.Events) == 0 && len(page.SkippedSequences) == 0 {
			if p.trySingleItem(page, ei, si) {
				return 0, false, true
			}
			seq, hasSeq := p.firstUnreported(ei, si)
			return seq, hasSeq, false
		}
		page.NextAfterSequence = lastCursor
		return 0, false, true
	}

	// All remaining items fit in continuation form; check whether the terminal
	// cursor and has_more=false fit too.
	candidate := *page
	candidate.HasMore = false
	candidate.NextAfterSequence = p.terminalNext
	if p.server.responseDataFitsWire(p.req, candidate) {
		*page = candidate
		return 0, false, true
	}
	if lastCursor == p.terminalNext && len(added) > 1 {
		last := added[len(added)-1]
		if last.isEvent {
			page.Events = page.Events[:len(page.Events)-1]
		} else {
			page.SkippedSequences = page.SkippedSequences[:len(page.SkippedSequences)-1]
		}
		lastCursor = last.prevCursor
	}
	page.HasMore = true
	page.NextAfterSequence = lastCursor
	if !p.server.responseDataFitsWire(p.req, *page) {
		seq, hasSeq := p.firstUnreported(0, 0)
		return seq, hasSeq, false
	}
	return 0, false, true
}

func replayCannotFitMessage(seq uint64) string {
	return fmt.Sprintf("replay page cannot fit the output frame limit at sequence %d (pass after_sequence=%d to skip)", seq, seq)
}

func (p *replayPager) respondCannotFit(page replayPage, failedSeq uint64, hasFailed bool) {
	if !hasFailed {
		errMsg := "replay page cannot fit the output frame limit"
		full := map[string]any{
			"connection_id":       page.ConnectionID,
			"session":             page.Session,
			"next_after_sequence": page.NextAfterSequence,
			"has_more":            false,
			"latest_sequence":     page.LatestSequence,
		}
		minimal := map[string]any{
			"next_after_sequence": page.NextAfterSequence,
			"has_more":            false,
			"latest_sequence":     page.LatestSequence,
		}
		p.server.sendStructuredReplayError(p.req, errMsg, full, minimal)
		return
	}
	hasMore := (len(p.rest) > 0 && p.rest[len(p.rest)-1].sequence > failedSeq) ||
		(len(p.skippedAfter) > 0 && p.skippedAfter[len(p.skippedAfter)-1] > failedSeq) ||
		p.capAt > failedSeq
	errMsg := replayCannotFitMessage(failedSeq)
	full := map[string]any{
		"connection_id":       page.ConnectionID,
		"session":             page.Session,
		"sequence":            failedSeq,
		"next_after_sequence": failedSeq,
		"has_more":            hasMore,
		"latest_sequence":     page.LatestSequence,
	}
	minimal := map[string]any{
		"sequence":            failedSeq,
		"next_after_sequence": failedSeq,
		"has_more":            hasMore,
		"latest_sequence":     page.LatestSequence,
	}
	p.server.sendStructuredReplayError(p.req, errMsg, full, minimal)
}

func (s *Server) sendStructuredReplayError(req Request, errMsg string, full, minimal map[string]any) {
	fits := func(resp Response) bool {
		probe := resp
		probe.Sequence = math.MaxUint64
		line, err := encodeLine(probe)
		return err == nil && len(line) <= maxOutputFrameBytes
	}
	if full != nil {
		resp := Response{ID: req.ID, Type: "error", Error: errMsg, Data: full}
		if fits(resp) {
			s.writeJSON(resp)
			return
		}
	}
	if minimal != nil {
		resp := Response{ID: req.ID, Type: "error", Error: errMsg, Data: minimal}
		if fits(resp) {
			s.writeJSON(resp)
			return
		}
		noID := Response{Type: "error", Error: errMsg, Data: minimal}
		if fits(noID) {
			s.writeJSON(noID)
			return
		}
	}
	s.writeJSON(Response{ID: req.ID, Type: "error", Error: errMsg})
}

type listConnectionsPage struct {
	Session             string                    `json:"session"`
	ReplayLog           string                    `json:"replay_log,omitempty"`
	Connections         []replayConnectionSummary `json:"connections"`
	HasMore             bool                      `json:"has_more"`
	NextAfterConnection string                    `json:"next_after_connection,omitempty"`
}

func (s *Server) handleListConnections(req Request) {
	s.writeMu.Lock()
	s.flushDeltaLocked()
	s.mu.Lock()
	liveSession := s.state.sessionID
	s.mu.Unlock()
	if s.replayPaused {
		s.writeMu.Unlock()
		s.respond(req, nil, errors.New("replay is paused while the session is being renamed"))
		return
	}
	sessionID := req.Session
	if sessionID == "" {
		sessionID = req.ResumeSession
	}
	if sessionID == "" {
		sessionID = liveSession
	}
	if err := session.ValidateSessionID(sessionID); err != nil {
		s.writeMu.Unlock()
		s.respond(req, nil, err)
		return
	}
	owner := s.replayLogID
	if owner == "" {
		owner = liveSession
	}
	isLiveSession := sessionID == owner || (owner != "" && sameReplaySession(sessionID, owner))
	var liveConn replayConnectionSummary
	if isLiveSession && s.connectionID != "" {
		var oldest uint64
		if len(s.eventHistory) > 0 {
			oldest = s.eventHistory[0].sequence
		}
		latest := max(s.sequence, s.evictedSeq)
		for _, seq := range s.skippedSeqs {
			if seq > latest {
				latest = seq
			}
		}
		liveConn = replayConnectionSummary{
			ConnectionID:   s.connectionID,
			Current:        true,
			OldestSequence: oldest,
			LatestSequence: latest,
			Truncated:      s.evictedSeq > 0,
		}
	}
	liveHealth := s.replayLogHealthLocked()
	pendingFailed, pendingConns := s.pendingConnectionsLocked(sessionID)
	s.writeMu.Unlock()

	fileConns, fileHealth, fileExists, err := listReplayConnections(sessionID)
	if err != nil {
		s.respond(req, nil, err)
		return
	}
	if !fileExists && !isLiveSession && !pendingFailed && len(pendingConns) == 0 {
		exists, statErr := sessionTranscriptExists(sessionID)
		if statErr != nil {
			s.respond(req, nil, statErr)
			return
		}
		if !exists {
			s.respond(req, nil, fmt.Errorf("unknown session %q", sessionID))
			return
		}
	}

	byID := map[string]int{}
	out := make([]replayConnectionSummary, 0, len(fileConns)+len(pendingConns)+1)
	for _, c := range fileConns {
		byID[c.ConnectionID] = len(out)
		out = append(out, c)
	}
	for _, p := range pendingConns {
		if idx, ok := byID[p.ConnectionID]; ok {
			if p.LatestSequence > out[idx].LatestSequence {
				out[idx].LatestSequence = p.LatestSequence
			}
			if p.Truncated {
				out[idx].Truncated = true
			}
			continue
		}
		byID[p.ConnectionID] = len(out)
		out = append(out, p)
	}
	if isLiveSession && liveConn.ConnectionID != "" {
		if idx, ok := byID[liveConn.ConnectionID]; ok {
			out[idx] = liveConn
		} else {
			out = append(out, liveConn)
		}
	}

	if req.AfterConnection != "" {
		idx := -1
		for i, c := range out {
			if c.ConnectionID == req.AfterConnection {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.respond(req, nil, fmt.Errorf("unknown after_connection %q", req.AfterConnection))
			return
		}
		out = out[idx+1:]
	}

	health := fileHealth
	if isLiveSession {
		health = liveHealth
	} else if pendingFailed {
		health = replayHealthFailed
	}
	page := listConnectionsPage{
		Session:     sessionID,
		ReplayLog:   health,
		Connections: []replayConnectionSummary{},
	}
	empty := page
	empty.HasMore = true
	envelope, envErr := encodeLine(Response{ID: req.ID, Type: "response", Sequence: math.MaxUint64, Data: empty})
	if envErr != nil {
		s.respond(req, nil, fmt.Errorf("list_connections page cannot fit the output frame limit"))
		return
	}
	// Reserve room for "has_more":false (+1 byte over true) and optional next_after_connection.
	interior := maxOutputFrameBytes - (len(envelope) - 2) - 1
	if interior < 0 {
		interior = 0
	}
	used := 0
	for i, conn := range out {
		encodedConn, mErr := json.Marshal(conn)
		if mErr != nil {
			s.respond(req, nil, mErr)
			return
		}
		extra := len(encodedConn)
		if len(page.Connections) > 0 {
			extra++
		}
		nextFieldLen := 0
		if i < len(out)-1 {
			if nextJSON, nErr := json.Marshal(conn.ConnectionID); nErr == nil {
				nextFieldLen = len(`,"next_after_connection":`) + len(nextJSON)
			}
		}
		if used+extra+nextFieldLen > interior {
			page.HasMore = true
			break
		}
		page.Connections = append(page.Connections, conn)
		page.HasMore = i < len(out)-1
		if page.HasMore {
			page.NextAfterConnection = conn.ConnectionID
		} else {
			page.NextAfterConnection = ""
		}
		used += extra
	}
	for len(page.Connections) > 0 && !s.responseDataFitsWire(req, page) {
		page.Connections = page.Connections[:len(page.Connections)-1]
		page.HasMore = true
		if n := len(page.Connections); n > 0 {
			page.NextAfterConnection = page.Connections[n-1].ConnectionID
		} else {
			page.NextAfterConnection = ""
		}
	}
	if len(page.Connections) == 0 && len(out) > 0 {
		cand := page
		cand.Connections = []replayConnectionSummary{out[0]}
		cand.HasMore = len(out) > 1
		if cand.HasMore {
			cand.NextAfterConnection = out[0].ConnectionID
		} else {
			cand.NextAfterConnection = ""
		}
		if s.responseDataFitsWire(req, cand) {
			page = cand
		}
	}
	for {
		if !s.responseDataFitsWire(req, page) || (page.HasMore && len(page.Connections) == 0) {
			s.respond(req, nil, fmt.Errorf("list_connections page cannot fit the output frame limit"))
			return
		}
		err := s.writeSizedResponse(req, page)
		if err == nil {
			return
		}
		if !errors.Is(err, errReplayFrameLimit) || len(page.Connections) <= 1 {
			s.respond(req, nil, err)
			return
		}
		page.Connections = page.Connections[:len(page.Connections)-1]
		page.HasMore = true
		page.NextAfterConnection = page.Connections[len(page.Connections)-1].ConnectionID
	}
}

// replayPageFits reports whether page, once encoded as this request's
// response, stays inside one output frame.
func replayPageFits(req Request, page replayPage) bool {
	return responseDataFits(req, page)
}

func responseDataFits(req Request, data any) bool {
	line, err := encodeLine(Response{ID: req.ID, Type: "response", Sequence: math.MaxUint64, Data: data})
	return err == nil && len(line) <= maxOutputFrameBytes
}

func (s *Server) nextResponseSeqLocked(resp Response) uint64 {
	if s.gap != nil && s.responseFollowsGapLocked(resp) {
		return s.sequence + 2
	}
	return s.sequence + 1
}

// nextSizedResponseSeqLocked returns the wire sequence used to judge whether a
// sized response (replay or list_connections) fits the output frame limit.
// Temporary output backpressure defers the response rather than forcing
// gap-first sequence growth to fail the frame-limit check.
func (s *Server) nextSizedResponseSeqLocked(resp Response) uint64 {
	if s.gap == nil || s.output == nil || !s.output.usable() {
		return s.sequence + 1
	}
	size1 := s.responseSizeLocked(resp)
	if len(s.heldOut) > 0 || !s.output.canAdmit(size1, true) {
		return s.sequence + 1
	}
	return s.nextResponseSeqLocked(resp)
}

func (s *Server) encodeWithWireSeq(req Request, data any) ([]byte, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	resp := Response{ID: req.ID, Type: "response", Data: data}
	resp.Sequence = s.nextSizedResponseSeqLocked(resp)
	return encodeLine(resp)
}

func (s *Server) responseDataFitsWire(req Request, data any) bool {
	if responseDataFits(req, data) {
		return true
	}
	line, err := s.encodeWithWireSeq(req, data)
	return err == nil && len(line) <= maxOutputFrameBytes
}

func loadReplayLogChecked(sessionID, connectionID string) ([]replayEvent, uint64, uint64, []uint64, string, error) {
	events, evicted, capAt, oversized, known, err := loadReplayLog(sessionID, connectionID)
	if err != nil {
		return nil, 0, 0, nil, "", err
	}
	if !known {
		return nil, 0, 0, nil, "", fmt.Errorf("%w %q", errReplayLogUnknown, connectionID)
	}
	health := replayHealthOK
	if capAt > 0 {
		health = replayHealthCapped
	}
	return events, evicted, capAt, oversized, health, nil
}

func (s *Server) pendingViewLocked(sessionID, conn string) replayPendingView {
	var view replayPendingView
	for _, key := range s.replayQueueKeysLocked(sessionID) {
		if g := s.replayGaps[key]; g != nil && (len(g.payload) > 0 || len(g.items) > 0) {
			view.sessionFailed = true
			for _, item := range g.items {
				if item.conn == conn {
					view.connSeen = true
					if item.seq > 0 {
						view.seqs = append(view.seqs, item.seq)
					}
				}
			}
		}
		for _, boundary := range s.pendingBoundaries[key] {
			view.sessionFailed = true
			var head struct {
				ConnectionID string `json:"connection_id"`
			}
			if json.Unmarshal(boundary, &head) == nil && head.ConnectionID == conn {
				view.connSeen = true
			}
		}
	}
	return view
}

func (s *Server) pendingConnectionsLocked(sessionID string) (bool, []replayConnectionSummary) {
	var sessionFailed bool
	byID := map[string]int{}
	var conns []replayConnectionSummary
	note := func(conn string, seq uint64, truncated bool) {
		if conn == "" {
			return
		}
		if idx, ok := byID[conn]; ok {
			if seq > conns[idx].LatestSequence {
				conns[idx].LatestSequence = seq
			}
			if truncated {
				conns[idx].Truncated = true
			}
			return
		}
		byID[conn] = len(conns)
		conns = append(conns, replayConnectionSummary{
			ConnectionID:   conn,
			LatestSequence: seq,
			Truncated:      truncated,
		})
	}
	for _, key := range s.replayQueueKeysLocked(sessionID) {
		if g := s.replayGaps[key]; g != nil && (len(g.payload) > 0 || len(g.items) > 0) {
			sessionFailed = true
			for _, item := range g.items {
				note(item.conn, item.seq, true)
			}
		}
		for _, boundary := range s.pendingBoundaries[key] {
			sessionFailed = true
			var head struct {
				ConnectionID string `json:"connection_id"`
				Sequence     uint64 `json:"sequence"`
			}
			if json.Unmarshal(boundary, &head) == nil {
				note(head.ConnectionID, head.Sequence, false)
			}
		}
	}
	return sessionFailed, conns
}

func replayFileExists(sessionID string) bool {
	path, err := replayLogPath(sessionID)
	if err != nil {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false
	}
	return true
}

func (s *Server) recoverQueuedLogsLocked() {
	ids := map[string]bool{}
	for id, queued := range s.pendingBoundaries {
		if len(queued) > 0 {
			ids[id] = true
		}
	}
	for id, g := range s.replayGaps {
		if g != nil && (len(g.payload) > 0 || len(g.items) > 0) {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return
	}
	savedLog, savedID, savedHealth := s.replayLog, s.replayLogID, s.replayHealth
	for id := range ids {
		var log *replayLog
		closeAfter := false
		own := id == savedID && savedLog != nil
		if own {
			log = savedLog
		} else {
			var err error
			// Never create a path that rename or delete already removed. A session
			// that still exists may get its first file, because the boundary has
			// nowhere else to go. The liveness check holds the management lock
			// across that create.
			if replayFileExists(id) {
				log, err = openReplayLogExisting(id)
			} else {
				alive, liveErr := session.SessionAlive(id, func(canonical string) error {
					if replayFileExists(canonical) {
						opened, openErr := openReplayLogExisting(canonical)
						log = opened
						return openErr
					}
					opened, openErr := openReplayLog(canonical)
					log = opened
					return openErr
				})
				if liveErr != nil || !alive {
					continue
				}
			}
			if err != nil || log == nil {
				continue
			}
			closeAfter = true
		}
		s.replayLog = log
		s.replayLogID = id
		// The current log can still rotate around this connection. A file another
		// process may have resumed is only appended, so its newest connection stays.
		s.drainBoundariesLocked(id, !own)
		s.flushGapLocked(id, nil, !own)
		if closeAfter {
			_ = s.closeReplayLogLocked()
		}
	}
	s.replayLog = savedLog
	s.replayLogID = savedID
	s.replayHealth = savedHealth
	if savedLog != nil && savedID != "" {
		s.noteOpenHealthLocked()
	}
}

func (s *Server) moveReplayQueueLocked(from, to string) {
	if from == "" || to == "" || from == to {
		return
	}
	if s.replayGaps != nil {
		if g := s.replayGaps[from]; g != nil {
			s.replayGaps[to] = g
			delete(s.replayGaps, from)
		}
	}
	if len(s.pendingBoundaries[from]) > 0 {
		if s.pendingBoundaries == nil {
			s.pendingBoundaries = map[string][][]byte{}
		}
		s.pendingBoundaries[to] = append(s.pendingBoundaries[to], s.pendingBoundaries[from]...)
		delete(s.pendingBoundaries, from)
	}
}

func (s *Server) clearReplayQueueLocked(id string) {
	if id == "" {
		return
	}
	for _, key := range s.replayQueueKeysLocked(id) {
		delete(s.replayGaps, key)
		delete(s.pendingBoundaries, key)
	}
}

// replayQueueKeysLocked returns queued ids that name this session. On a
// case-sensitive volume two ids that differ only by case are different
// sessions, so a case alias is included only when it is the same transcript.
// The caller holds writeMu.
func (s *Server) replayQueueKeysFor(ids ...string) []string {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	seen := map[string]bool{}
	var keys []string
	for _, id := range ids {
		for _, key := range s.replayQueueKeysLocked(id) {
			if seen[key] {
				continue
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

func (s *Server) moveReplayQueues(keys []string, to string) {
	if canonical, err := session.CanonicalSessionID(to); err == nil && canonical != "" {
		to = canonical
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	seen := map[string]bool{}
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		s.moveReplayQueueLocked(key, to)
	}
}

func (s *Server) replayStoreID() string {
	if s.app == nil || s.app.Store == nil {
		return ""
	}
	return s.app.Store.ID
}

// finishReplayHandoff binds the destination before any later event. The
// release hook already did this when the switch succeeded; this covers a
// switch whose hook was not installed and refreshes the reported session.
func (s *Server) finishReplayHandoff(before string) {
	storeID := s.replayStoreID()
	s.writeMu.Lock()
	pending := s.replayHandoff || (storeID != "" && s.replayLogID != storeID)
	s.writeMu.Unlock()
	if pending || storeID != before {
		s.rebindReplayLog()
	}
	// Resume of the same session resets runner totals without rebinding.
	// The reported state still has to match.
	s.refreshState()
}

func (s *Server) replayQueueKeysLocked(id string) []string {
	if id == "" {
		return nil
	}
	keys := []string{id}
	seen := map[string]bool{id: true}
	consider := func(key string) {
		if key == "" || seen[key] {
			return
		}
		if key != id && !sameReplaySession(key, id) {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}
	for key := range s.replayGaps {
		consider(key)
	}
	for key := range s.pendingBoundaries {
		consider(key)
	}
	return keys
}

func sameReplaySession(a, b string) bool {
	return session.SameSessionFile(a, b)
}

func capCovers(after, capAt uint64) bool {
	// capAt is the first sequence that was not stored. A cursor that has already
	// consumed every earlier event (after+1 >= capAt) has reached that gap.
	if capAt == 0 {
		return false
	}
	return after >= capAt-1
}

func (s *Server) outputOpen() bool {
	s.mu.Lock()
	failed := s.outputFailed
	s.mu.Unlock()
	if failed {
		return false
	}
	return s.output == nil || s.output.usable()
}

// replaySourcePrepareLocked returns the in-memory buffer for the live
// connection. A durable read only records which session to load; the file is
// parsed after writeMu is released. writeMu is already held.
func (s *Server) replaySourcePrepareLocked(sessionID, connectionID, liveSession string) (history []replayEvent, evicted uint64, skipped []uint64, capAt uint64, durable bool, replayLog string, err error) {
	if s.replayPaused {
		return nil, 0, nil, 0, false, "", errors.New("replay is paused while the session is being renamed")
	}
	replayLog = s.replayLogHealthLocked()
	sameConnection := connectionID == s.connectionID || (connectionID == "" && s.connectionID == "")
	owner := s.replayLogID
	if owner == "" {
		owner = liveSession
	}
	sameSession := sessionID == "" || sessionID == owner || (owner != "" && sameReplaySession(sessionID, owner))
	live := sameConnection && sameSession
	if live {
		history = append([]replayEvent(nil), s.eventHistory...)
		// The durable file cap does not apply to events still in memory.
		return history, s.evictedSeq, append([]uint64(nil), s.skippedSeqs...), 0, false, replayLog, nil
	}
	if !sameSession {
		// Health comes from the file this page reads, not the live writer.
		replayLog = ""
	}
	return nil, 0, nil, 0, true, replayLog, nil
}

func (s *Server) replayLogHealth() string {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.replayLogHealthLocked()
}

func (s *Server) replayLogHealthLocked() string {
	if s.replayHealth == "" || (s.replayLog != nil && s.replayLog.status() == replayHealthFailed) {
		return replayHealthFailed
	}
	return s.replayHealth
}

// pluginsList renders the registry's discovery outcome for
// list_plugins: the same information /plugins shows — name, version,
// description, tools, state (loaded / disabled / skipped), and the
// reason as "error" for a skipped plugin.
func (s *Server) pluginsList() []map[string]any {
	if s.app.Plugins == nil {
		return []map[string]any{}
	}
	infos := s.app.Plugins.Infos()
	list := make([]map[string]any, 0, len(infos))
	for _, info := range infos {
		item := map[string]any{
			"name": info.Name, "version": info.Version,
			"description": info.Description, "tools": info.Tools,
			"state": info.State,
		}
		if info.Reason != "" {
			item["error"] = info.Reason
		}
		list = append(list, item)
	}
	return list
}

// modelsList renders the resolved providers and their models for
// list_models: the same values App.Setup resolves for the current
// model (per-model overrides applied, defaults filled), not the raw
// config file. Providers are in config order (sorted by name); a
// provider's flat model is listed too when it is not in its models
// array.
func (s *Server) modelsList() []map[string]any {
	cfg := s.app.Config
	if cfg == nil {
		return []map[string]any{}
	}
	list := make([]map[string]any, 0, len(cfg.Providers))
	for _, name := range cfg.ProviderNames() {
		prov := cfg.Providers[name]
		api, _ := config.NormalizeAPI(prov.API)
		item := map[string]any{"name": name, "api": api}
		models := make([]map[string]any, 0, len(prov.Models)+1)
		seen := map[string]bool{}
		add := func(id string) {
			if seen[id] {
				return
			}
			mdl, ok := prov.ResolveModel(id)
			if !ok {
				return
			}
			seen[id] = true
			cw := config.DefaultContextWindow
			if mdl.ContextWindow != nil {
				cw = *mdl.ContextWindow
			}
			mt := config.DefaultMaxTokens
			if mdl.MaxTokens != nil {
				mt = *mdl.MaxTokens
			}
			models = append(models, map[string]any{
				"id": mdl.ID, "name": mdl.Name, "api": mdl.API,
				"context_window": cw, "max_tokens": mt, "input": mdl.Input,
			})
		}
		for _, e := range prov.Models {
			add(e.ID)
		}
		if prov.Model != "" {
			add(prov.Model)
		}
		item["models"] = models
		list = append(list, item)
	}
	return list
}

// skillsList renders the discovered skills for list_skills: the same
// name+description listing the system prompt carries.
func (s *Server) skillsList() []map[string]any {
	list := make([]map[string]any, 0, len(s.app.Skills))
	for _, sk := range s.app.Skills {
		list = append(list, map[string]any{"name": sk.Name, "description": sk.Description})
	}
	return list
}

func (s *Server) jobsList() []map[string]any {
	jobs := s.app.Cfg.Exec.Jobs()
	list := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		snap := j.Snapshot()
		item := map[string]any{
			"id": snap.ID, "status": fmt.Sprintf("%s", snap.Status),
			"elapsed": j.Elapsed().Seconds(), "command": snap.Command,
		}
		if snap.Cwd != "" {
			item["cwd"] = snap.Cwd
		}
		if snap.OutputFile != "" {
			item["output_file"] = snap.OutputFile
		}
		if snap.Identity.PID > 0 {
			item["pid"] = snap.Identity.PID
		}
		if snap.Identity.PGID > 0 {
			item["pgid"] = snap.Identity.PGID
		}
		if snap.Adopted {
			item["adopted"] = true
		}
		if snap.RecoveryNote != "" {
			item["recovery_note"] = snap.RecoveryNote
		}
		if snap.WaitError != "" {
			item["wait_error"] = snap.WaitError
			item["error"] = snap.WaitError
		}
		if snap.Status == tools.JobDone {
			if !snap.Result.ExitCodeUnknown {
				code := snap.Result.ExitCode
				item["exit_code"] = &code
			}
			if snap.Result.Err != nil {
				item["error"] = snap.Result.Err.Error()
			}
		} else if snap.Status == tools.JobUnknown && snap.RecoveryNote != "" {
			item["error"] = snap.RecoveryNote
		}
		list = append(list, item)
	}
	return list
}

// ask is Config.Ask for RPC mode: it emits the approval_request (with
// the id the GUI must echo) and blocks until the GUI answers, the turn
// is aborted, or the server shuts down. The loop emits EventApproval
// before calling ask; onEvent deliberately ignores that event, or the
// request would go out twice.
func (s *Server) ask(req agent.ApprovalRequest) (bool, error) {
	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	s.approvalsMu.Lock()
	mode := s.app.Cfg.ApprovalMode()
	if (mode == approvalmode.FullAccess || mode == approvalmode.Auto) && !s.app.Cfg.ApprovalRequired(mode, req) {
		s.approvalsMu.Unlock()
		err := ctx.Err()
		return err == nil, err
	}
	if s.isDetached() {
		s.approvalsMu.Unlock()
		return false, agent.ErrApprovalDetached
	}
	if err := ctx.Err(); err != nil {
		s.approvalsMu.Unlock()
		return false, err
	}
	s.apprSeq++
	id := s.scopedRequestID("appr", s.apprSeq)
	ch := make(chan approvalAnswer, 1)
	s.approvals[id] = pendingApproval{ch: ch, req: req}
	s.approvalsMu.Unlock()
	defer func() { s.approvalsMu.Lock(); delete(s.approvals, id); s.approvalsMu.Unlock() }()
	s.writeEvent(Event{Type: "approval_request", ID: id, Tool: req.ToolName, ToolCallID: req.ToolCallID, InvocationID: req.InvocationID, TargetPath: req.TargetPath, Args: parseToolArgs(req.Arguments), Prompt: req.Prompt()})
	var timeoutCh <-chan time.Time
	if s.approvalTimeout > 0 {
		timer := time.NewTimer(s.approvalTimeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	select {
	case ans := <-ch:
		return ans.approved, ans.err
	case <-timeoutCh:
		return false, fmt.Errorf("%w: approval request %s after %s", agent.ErrApprovalTimedOut, id, s.approvalTimeout)
	case <-ctx.Done():
		if s.isDetached() {
			return false, agent.ErrApprovalDetached
		}
		return false, ctx.Err()
	case <-s.done:
		if s.isDetached() {
			return false, agent.ErrApprovalDetached
		}
		return false, errShutdown
	}
}

// confirmContinuation is Config.ConfirmContinuation for RPC mode: it
// emits a continuation_request (with the id the GUI must echo) and
// blocks until the GUI answers, the turn is aborted, or the server
// shuts down. It is a separate channel from approval_request on
// purpose: the doom-loop question is not a permission.
func (s *Server) confirmContinuation(req agent.ContinuationRequest) (agent.ContinuationDecision, error) {
	s.turnMu.Lock()
	ctx := s.turnCtx
	s.turnMu.Unlock()
	if req.Context != nil {
		ctx = req.Context
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.isDetached() {
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, agent.ErrApprovalDetached
	}
	if err := ctx.Err(); err != nil {
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, err
	}
	s.continuationsMu.Lock()
	if s.isDetached() {
		s.continuationsMu.Unlock()
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, agent.ErrApprovalDetached
	}
	s.contSeq++
	id := s.scopedRequestID("cont", s.contSeq)
	ch := make(chan agent.ContinuationDecision, 1)
	errCh := make(chan error, 1)
	s.continuations[id] = continuationWait{ch: ch, err: errCh}
	s.continuationsMu.Unlock()
	defer func() {
		s.continuationsMu.Lock()
		delete(s.continuations, id)
		s.continuationsMu.Unlock()
	}()
	s.writeEvent(Event{
		Type: "continuation_request", ID: id, Tool: req.ToolName,
		Prompt: req.InputPreview, RepeatCount: req.RepeatCount, Threshold: req.Threshold,
	})
	var timeoutCh <-chan time.Time
	if s.approvalTimeout > 0 {
		timer := time.NewTimer(s.approvalTimeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	select {
	case dec := <-ch:
		return dec, nil
	case err := <-errCh:
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, err
	case <-timeoutCh:
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, fmt.Errorf("%w: continuation request %s after %s", agent.ErrApprovalTimedOut, id, s.approvalTimeout)
	case <-ctx.Done():
		if s.isDetached() {
			return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, agent.ErrApprovalDetached
		}
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, ctx.Err()
	case <-s.done:
		if s.isDetached() {
			return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, agent.ErrApprovalDetached
		}
		return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, errShutdown
	}
}

func (s *Server) handleContinuationResponse(req Request) {
	if err := s.checkResponseConnection(req, "continuation", req.ContinuationID); err != nil {
		s.respond(req, nil, err)
		return
	}
	dec := agent.ContinuationDecision{Outcome: agent.ContinuationOutcome(req.Decision), UpdatedArgs: req.UpdatedArgs}
	switch dec.Outcome {
	case agent.ContinuationOnce, agent.ContinuationSession, agent.ContinuationDeny:
	default:
		s.respond(req, nil, fmt.Errorf("unknown continuation decision %q", req.Decision))
		return
	}
	if dec.UpdatedArgs != "" {
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(dec.UpdatedArgs), &args); err != nil || args == nil {
			s.respond(req, nil, fmt.Errorf("updated_args must be a JSON object"))
			return
		}
	}
	wait, ok := popPending(&s.continuationsMu, &s.continuations, req.ContinuationID)
	if !ok {
		s.respond(req, nil, fmt.Errorf("unknown continuation id %q", req.ContinuationID))
		return
	}
	select {
	case wait.ch <- dec:
	default:
	}
	s.respond(req, map[string]any{"ok": true}, nil)
}

// askQuestion is Config.AskQuestion for RPC mode: it emits a
// question_request and blocks until the GUI answers with
// question_response, the turn is aborted, or the server shuts down.
func (s *Server) askQuestion(req agent.QuestionRequest) (agent.QuestionAnswers, error) {
	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if s.isDetached() {
		return agent.QuestionAnswers{}, agent.ErrApprovalDetached
	}
	if err := ctx.Err(); err != nil {
		return agent.QuestionAnswers{}, err
	}
	s.questionsMu.Lock()
	if s.isDetached() {
		s.questionsMu.Unlock()
		return agent.QuestionAnswers{}, agent.ErrApprovalDetached
	}
	s.questSeq++
	id := s.scopedRequestID("quest", s.questSeq)
	ch := make(chan questionAnswer, 1)
	s.questions[id] = ch
	s.questionsMu.Unlock()
	defer func() { s.questionsMu.Lock(); delete(s.questions, id); s.questionsMu.Unlock() }()
	s.writeEvent(Event{Type: "question_request", ID: id, Questions: req.Questions})
	var timeoutCh <-chan time.Time
	if s.approvalTimeout > 0 {
		timer := time.NewTimer(s.approvalTimeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	select {
	case qa := <-ch:
		return qa.ans, qa.err
	case <-timeoutCh:
		return agent.QuestionAnswers{}, fmt.Errorf("%w: question request %s after %s", agent.ErrApprovalTimedOut, id, s.approvalTimeout)
	case <-ctx.Done():
		if s.isDetached() {
			return agent.QuestionAnswers{}, agent.ErrApprovalDetached
		}
		return agent.QuestionAnswers{}, ctx.Err()
	case <-s.done:
		if s.isDetached() {
			return agent.QuestionAnswers{}, agent.ErrApprovalDetached
		}
		return agent.QuestionAnswers{}, errShutdown
	}
}

func (s *Server) handleQuestionResponse(req Request) {
	if err := s.checkResponseConnection(req, "question", req.QuestionID); err != nil {
		s.respond(req, nil, err)
		return
	}
	ch, ok := popPending(&s.questionsMu, &s.questions, req.QuestionID)
	if !ok {
		s.respond(req, nil, fmt.Errorf("unknown question id %q", req.QuestionID))
		return
	}
	select {
	case ch <- questionAnswer{ans: agent.QuestionAnswers{Answers: req.Answers}}:
	default:
	}
	s.respond(req, map[string]any{"ok": true}, nil)
}

func (s *Server) failQuestions(err error) {
	s.questionsMu.Lock()
	pending := s.questions
	s.questions = map[string]chan questionAnswer{}
	s.questionsMu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- questionAnswer{err: err}:
		default:
		}
	}
}

func (s *Server) failContinuations(err error) {
	s.continuationsMu.Lock()
	pending := s.continuations
	s.continuations = map[string]continuationWait{}
	s.continuationsMu.Unlock()
	for _, wait := range pending {
		select {
		case wait.err <- err:
		default:
		}
	}
}

// onEvent translates the loop's event stream into RPC events. It runs
// on the agent goroutine (emit is synchronous in Run), so turnUsage
// and turnOutcome need no locking.
func (s *Server) onEvent(ev agent.Event) {
	if ev.Kind == agent.EventNotice {
		e := Event{Type: "notice", Session: ev.SessionID, Text: ev.Text, Job: ev.JobID, Status: ev.NoticeLevel}
		if ev.Err != nil {
			e.Error = ev.Err.Error()
		}
		s.noticeMu.Lock()
		readySent := s.readySent
		if !readySent {
			s.preReadyNotices = append(s.preReadyNotices, e)
		}
		s.noticeMu.Unlock()
		if readySent {
			s.writeEvent(e)
		}
		return
	}

	s.turnMu.Lock()
	s.stepID = ev.StepID
	s.turnMu.Unlock()

	switch ev.Kind {
	case agent.EventTextDelta:
		s.writeEvent(Event{Type: "text_delta", Text: ev.Text})
	case agent.EventThinkingDelta:
		s.writeEvent(Event{Type: "thinking_delta", Text: ev.Text})
	case agent.EventThinkingEnd:
		s.writeEvent(Event{Type: "thinking_end", Text: ev.Text})
	case agent.EventStepUsage:
		if s.turnUsage.CanAdd(ev.Usage) {
			s.turnUsage.Add(ev.Usage)
		}
		s.writeEvent(Event{Type: "step_usage", Usage: usageJSON(ev.Usage)})
	case agent.EventLLMRequest:
		s.writeEvent(Event{Type: "llm_request", Request: ev.Request, Operation: ev.Operation, Attempt: ev.Attempt})
	case agent.EventToolStart:
		s.writeEvent(Event{Type: "tool_start", Tool: ev.ToolName, ToolCallID: ev.ToolCallID, InvocationID: ev.InvocationID, Args: parseToolArgs(ev.ToolArgs)})
	case agent.EventSubtaskStarted:
		s.writeEvent(Event{Type: "subtask_started", Tool: ev.ToolName, ToolCallID: ev.ToolCallID, InvocationID: ev.InvocationID, OutputFile: ev.ToolOutputFile})
	case agent.EventToolEnd:
		out, trunc := capOutput(ev.ToolOutput, maxToolOutputChars)
		e := Event{Type: "tool_end", Tool: ev.ToolName, ToolCallID: ev.ToolCallID, InvocationID: ev.InvocationID, Output: out, Truncated: trunc || ev.ToolTruncated, CountLowerBound: ev.ToolCountLowerBound, Status: string(ev.ToolStatus), ExitCode: ev.ToolExitCode, OutputFile: ev.ToolOutputFile}
		if ev.ToolErr != nil {
			e.Error = ev.ToolErr.Error()
		}
		if ev.ToolDetail != "" {
			e.Detail = ev.ToolDetail
		}
		if ev.ToolName == "grep" || ev.ToolName == "glob" {
			e.Count = ev.ToolCount
		}
		s.writeEvent(e)
	case agent.EventToolBackgrounded:
		if s.backgroundOrigins == nil {
			s.backgroundOrigins = map[string]eventOrigin{}
		}
		s.turnMu.Lock()
		origin := eventOrigin{s.turnID, s.turnRequestID, ev.StepID}
		s.turnMu.Unlock()
		s.backgroundOrigins[ev.InvocationID] = origin
		s.writeEvent(Event{Type: "tool_backgrounded", Tool: ev.ToolName, ToolCallID: ev.ToolCallID, InvocationID: ev.InvocationID, Args: parseToolArgs(ev.ToolArgs), Job: ev.JobID})
	case agent.EventBackgroundWait:
		s.writeEvent(Event{Type: "background_wait", Jobs: ev.Text})
	case agent.EventToolBackgroundDone:
		origin := s.backgroundOrigins[ev.InvocationID]
		delete(s.backgroundOrigins, ev.InvocationID)
		out, trunc := capOutput(ev.ToolOutput, maxToolOutputChars)
		e := Event{OriginTurnID: origin.turnID, OriginRequestID: origin.requestID, OriginStepID: origin.stepID, Type: "tool_background_done", Job: ev.JobID, ToolCallID: ev.ToolCallID, InvocationID: ev.InvocationID, Output: out, Truncated: trunc, Status: string(ev.ToolStatus), ExitCode: ev.ToolExitCode, OutputFile: ev.ToolOutputFile}
		if ev.ToolErr != nil {
			e.Error = ev.ToolErr.Error()
		}
		s.writeEvent(e)
	case agent.EventApproval:
		// Ignored: ask() emits approval_request itself, with the id.
	case agent.EventApprovalReview:
		s.writeEvent(Event{Type: "approval_review", Tool: ev.ToolName, ToolCallID: ev.ToolCallID, InvocationID: ev.InvocationID, Decision: ev.Decision, Text: ev.Text})
	case agent.EventDone:
		s.turnOutcome = &turnOutcome{text: ev.Text, usage: ev.Usage, reason: ev.TerminalReason, outcome: ev.TaskOutcome}
	case agent.EventError:
		// The text survives an error-ended turn: on a step cap it
		// is the grace summary, otherwise the model's last message.
		// Without it the GUI gets an empty agent_settled.text
		// whenever a turn ends in error, even though the turn
		// produced an answer.
		s.turnOutcome = &turnOutcome{text: ev.Text, err: ev.Err, reason: ev.TerminalReason, outcome: ev.TaskOutcome}
	case agent.EventStopBlocked:
		s.writeEvent(Event{Type: "stop_blocked", Text: ev.Text})
	case agent.EventStepRetry:
		s.writeEvent(Event{Type: "step_retry", Text: ev.Text})
	case agent.EventStepDiscard:
		s.writeEvent(Event{Type: "step_discard", Text: ev.Text})
	}
}

func (s *Server) emitPendingAppNotices() {
	for _, n := range s.app.DrainPendingNotices() {
		e := Event{Type: "notice", Session: n.SessionID, Text: n.Message, Job: n.JobID}
		if n.Err != nil {
			e.Error = n.Err.Error()
		}
		s.writeEvent(e)
	}
}

// agentLoop runs one work item at a time until shutdown.
func (s *Server) agentLoop() {
	for {
		item, ok := s.takeWork()
		if !ok {
			return
		}
		if item.req.accepted != nil {
			// Publish the acceptance frame before events for this turn.
			<-item.req.accepted
		}
		if s.isDone() {
			return
		}
		switch item.kind {
		case workPrompt:
			s.runTurn(item.req)
		case workControl:
			s.doControl(item.req)
		}
		s.refreshState()
	}
}

func (s *Server) takeWork() (workItem, bool) {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	for len(s.work) == 0 && !s.closed {
		s.workReady.Wait()
	}
	if s.closed {
		return workItem{}, false
	}
	item := s.work[0]
	s.work = slices.Delete(s.work, 0, 1)
	s.promptRunning = item.kind == workPrompt
	return item, true
}

func (s *Server) finishPrompt() {
	s.workMu.Lock()
	s.promptRunning = false
	s.workMu.Unlock()
}

func (s *Server) refreshState() {
	s.mu.Lock()
	s.state.messages = len(s.app.History)
	s.state.sessionID = s.app.Store.ID
	s.state.turns = s.runner.Turns
	s.state.sessionUsage = s.runner.SessionUsage
	s.state.runUsage, s.state.runCost, s.state.metering = s.runner.RunUsage, s.runner.RunCost, s.runner.SessionMetering
	s.state.runCostKnown = s.runner.CurrentRunCost() != nil
	s.state.meteringAvailable = s.runner.MeteringAvailable
	s.state.sessionUsageComplete = s.runner.SessionUsageComplete()
	s.state.runUsageComplete = s.runner.RunUsageComplete()
	s.state.turnBudget = s.app.Cfg.LastTurnBudget
	s.state.currentCap, s.state.currentCapOK = s.app.CurrentCostCap()
	s.state.sessionCost = s.runner.SessionCost
	s.state.toolMode = string(s.runner.App.ToolMode())
	s.state.model, s.state.api = s.app.Cfg.Client.Model, s.app.Cfg.Client.API
	s.state.mode, s.state.root = s.app.Cfg.ApprovalMode(), s.app.Root
	s.state.workspaceTrusted = s.app.WorkspaceTrusted
	s.state.contextWindow, s.state.maxTokens = s.app.ContextLimit, s.app.Cfg.Client.MaxTokens
	stepsLimit, stepsLimited := s.app.EffectiveMaxSteps()
	if !stepsLimited {
		stepsLimit = 0
	}
	s.state.maxSteps = stepsLimit
	s.state.ratesConfigured = s.app.Rates.Configured
	s.state.fee = s.app.Cfg.Client.ProviderName() + " price unverified"
	s.mu.Unlock()
}

func (s *Server) setStreaming(v bool) {
	s.mu.Lock()
	s.state.streaming = v
	s.mu.Unlock()
}

// runTurn runs one task and ends it with exactly one agent_settled
// event, whatever happened: done, error, or aborted. The GUI waits
// for that event, never for the response (which only says accepted).
func (s *Server) runTurn(req Request) {
	s.setStreaming(true)
	s.turnUsage = llm.Usage{}
	s.turnOutcome = nil
	s.turnMu.Lock()
	s.turnAborted = false
	s.turnID = req.TurnID
	if s.turnID == "" {
		s.turnID = rand.Text()
	}
	s.turnRequestID = req.ID
	s.stepID = ""
	ctx, cancel := context.WithCancel(context.Background())
	s.turnCtx = ctx
	s.turnCancel = cancel
	s.workMu.Lock()
	if s.isDone() {
		cancel()
	} else {
		s.steeringTurn = s.turnID
	}
	s.workMu.Unlock()
	s.turnMu.Unlock()
	s.writeEvent(Event{Type: "turn_started", Text: truncateRunes(req.Message, 200)})
	previousCost := s.runner.SessionCost
	previousMetering := s.runner.SessionMetering
	s.runner.Handle(ctx, req.Message)
	s.turnMu.Lock()
	s.closeSteering()
	s.turnCancel = nil
	s.turnCtx = nil
	aborted := s.turnAborted
	s.turnMu.Unlock()
	cancel()

	usage := s.turnUsage
	var text string
	var err error
	reason := agent.TerminalReason("")
	outcome := agent.TaskOutcome("")
	if out := s.turnOutcome; out != nil {
		text = out.text
		reason = out.reason
		outcome = out.outcome
		if out.err == nil {
			usage = out.usage
		}
	}
	if s.runner.LastErr != nil {
		err = s.runner.LastErr
	}
	if aborted {
		// Cancellation is semantic, not an error (ACP/Codex rule):
		// the settled event carries reason "abort" and no error
		// string. The loop's own error (context cancelled) is
		// discarded here; the GUI reads Aborted + Reason.
		err = nil
		reason = agent.TerminalAbort
		outcome = agent.OutcomeAborted
	} else if reason == "" {
		if err != nil {
			reason = agent.TerminalError
		} else {
			reason = agent.TerminalEndTurn
		}
	}
	if outcome == "" {
		outcome = agent.TaskOutcomeForReason(reason)
	}
	s.setStreaming(false)
	s.refreshState()

	s.mu.Lock()
	st := s.state
	s.mu.Unlock()
	settled := Event{
		Type: "agent_settled", Text: text, Usage: usageJSON(usage),
		SessionUsage: usageJSON(st.sessionUsage), RunUsage: usageJSON(st.runUsage), Metering: &st.metering, Fee: s.feeLabel(), Aborted: aborted,
		Reason:   string(reason),
		Outcome:  string(outcome),
		ToolMode: st.toolMode,
		Budget:   budgetStatus(st),
	}
	if st.meteringAvailable && s.app.Rates.Configured && st.metering.UnpricedAttempts() == previousMetering.UnpricedAttempts() {
		c := st.sessionCost - previousCost
		settled.CostUSD = &c

	}
	if st.meteringAvailable && st.metering.PricedAttempts > 0 && st.metering.CostComplete() {
		sc := st.sessionCost
		settled.SessionCostUSD = &sc
	}
	settled.MeteringAvailable = &st.meteringAvailable
	settled.SessionUsageComplete = &st.sessionUsageComplete
	settled.RunUsageComplete = &st.runUsageComplete
	if !st.meteringAvailable {
		settled.SessionUsage = nil
		settled.Metering = nil
	}
	if st.runCostKnown {
		cost := st.runCost
		settled.RunCostUSD = &cost
	}
	if err != nil {
		settled.Error = err.Error()
	}
	s.finishPrompt()
	s.writeEvent(settled)
	s.turnMu.Lock()
	s.turnID = ""
	s.turnRequestID = ""
	s.stepID = ""
	s.turnMu.Unlock()
}

func textAttachmentMetadata(file llm.TextAttachment) map[string]any {
	return map[string]any{"path": file.Path, "media_type": "text/plain", "bytes": len(file.Content)}
}

// doControl runs one control request on the agent goroutine.
func (s *Server) doControl(req Request) {
	s.turnMu.Lock()
	s.turnID = rand.Text()
	s.turnRequestID = req.ID
	s.stepID = ""
	s.turnAborted = false
	ctx, cancel := context.WithCancel(context.Background())
	s.turnCtx, s.turnCancel = ctx, cancel
	if s.isDone() {
		cancel()
	}
	s.turnMu.Unlock()
	defer func() {
		cancel()
		s.turnMu.Lock()
		s.turnID, s.turnRequestID, s.stepID = "", "", ""
		s.turnCtx, s.turnCancel = nil, nil
		s.turnMu.Unlock()
	}()
	switch req.Type {
	case "prune_artifacts":
		report, err := session.PruneArtifacts(ctx, time.Now())
		replayDeleted, replayBytes, replayErr := pruneReplayLogs(time.Now())
		if err == nil {
			err = replayErr
		}
		s.respond(req, map[string]any{
			"deleted_blobs": report.DeletedBlobs, "reclaimed_bytes": report.ReclaimedBytes + replayBytes,
			"deleted_replay_logs": replayDeleted,
		}, err)
	case "clear":
		if err := s.runner.ClearHistory(); err != nil {
			s.respond(req, nil, err)
			return
		}
		s.refreshState()
		s.respond(req, map[string]any{"ok": true}, nil)
	case "compact":
		s.runner.Handle(ctx, "/compact")
		s.refreshState()
		if err := s.runner.LastErr; err != nil {
			var unavailable *turnbudget.Unavailable
			if errors.As(err, &unavailable) {
				s.writeJSON(Response{ID: req.ID, Type: "error", Error: err.Error(), Data: map[string]any{"reason": agent.TerminalBudgetUnavailable}})
				return
			}
			s.respond(req, nil, err)
			return
		}
		s.respond(req, map[string]any{"ok": true}, nil)
	case "rollback":
		n := req.Count
		if n <= 0 {
			n = 1
		}
		dropped, archive, err := s.runner.Rollback(n)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.refreshState()
		s.respond(req, map[string]any{"rolled_back": n, "dropped": dropped, "messages": len(s.app.History), "archive": archive}, nil)
	case "new_session":
		before := s.replayStoreID()
		s.armReplayHandoff()
		id, err := s.runner.NewSession()
		s.disarmReplayHandoff()
		s.finishReplayHandoff(before)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.respond(req, map[string]any{"session": id}, nil)
	case "skill":
		n, err := s.runner.LoadSkill(req.Name)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.refreshState()
		s.respond(req, map[string]any{"loaded": true, "bytes": n}, nil)
	case "attach_image":
		img, err := s.app.AttachImage(req.Path)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.respond(req, map[string]any{
			"attached": true, "path": img.Path, "media_type": img.MediaType,
			"bytes": img.Bytes, "width": img.Width, "height": img.Height,
		}, nil)
	case "attach_file":
		file, err := s.app.AttachFile(req.Path)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		data := textAttachmentMetadata(file)
		data["attached"] = true
		s.respond(req, data, nil)
	case "list_pending_files":
		files := make([]map[string]any, 0, len(s.app.PendingFiles))
		for _, file := range s.app.PendingFiles {
			files = append(files, textAttachmentMetadata(file))
		}
		s.respond(req, map[string]any{"files": files}, nil)
	case "set_model":
		provName, modelID, api, err := s.app.SwitchModel(req.Provider, req.Model)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.refreshState()
		s.respond(req, map[string]any{"provider": provName, "model": modelID, "api": api}, nil)
	case "rename_session":
		if req.Name == "" || req.New == "" {
			s.respond(req, nil, fmt.Errorf("rename_session needs {\"name\": old, \"new\": new}"))
			return
		}
		sourceID := req.Name
		if canonical, canonErr := session.CanonicalSessionID(req.Name); canonErr == nil && canonical != "" {
			sourceID = canonical
		}
		queueKeys := s.replayQueueKeysFor(sourceID, req.Name)
		current := s.app.Store != nil && s.app.Store.Owns(req.Name)
		if current {
			// The current file is renamed in place. There is no second session, so
			// the replay handle pauses and follows the new id. A retained session is
			// not the active log: its queue moves with the file and this handle stays.
			if err := s.pauseReplay(); err != nil {
				s.respond(req, nil, fmt.Errorf("cannot pause replay for rename: %w", err))
				return
			}
		}
		err := s.app.RenameSession(req.Name, req.New)
		if err == nil {
			// Active and inactive renames both keep every captured queue, including
			// a third case spelling. The active rebind then drains the moved queue.
			s.moveReplayQueues(queueKeys, req.New)
		}
		if current {
			s.refreshState()
			s.rebindReplayLog()
		}
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.refreshState()
		s.respond(req, map[string]any{"renamed": true, "from": req.Name, "to": req.New}, nil)
	case "resume_session":
		if req.Session == "" {
			s.respond(req, nil, fmt.Errorf("resume_session needs {\"session\": id}"))
			return
		}
		before := s.replayStoreID()
		s.armReplayHandoff()
		n, err := s.runner.ResumeSession(req.Session)
		s.disarmReplayHandoff()
		s.finishReplayHandoff(before)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.respond(req, map[string]any{
			"session": req.Session, "messages": n,
			"resumed_message": s.app.ResumedMessage, "recovered_jobs": s.app.RecoveredJobs,
			"recovery_notices": s.app.RecoveryNotices,
		}, nil)
		s.emitPendingAppNotices()
	case "steal_session":
		if req.Session == "" {
			s.respond(req, nil, fmt.Errorf("steal_session needs {\"session\": id}"))
			return
		}
		// The request itself is the confirmation: the lock is taken and the
		// session reopened together. A resume that finds the session busy
		// returns ErrSessionBusy and does not steal.
		before := s.replayStoreID()
		s.armReplayHandoff()
		n, err := s.runner.StealSession(req.Session, req.Rebind)
		s.disarmReplayHandoff()
		s.finishReplayHandoff(before)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.respond(req, map[string]any{
			"session": req.Session, "messages": n, "stolen": true,
			"resumed_message": s.app.ResumedMessage, "recovered_jobs": s.app.RecoveredJobs,
			"recovery_notices": s.app.RecoveryNotices,
		}, nil)
		s.emitPendingAppNotices()
	case "delete_session":
		if req.Session == "" {
			s.respond(req, nil, fmt.Errorf("delete_session needs {\"session\": id}"))
			return
		}
		if s.app.Store != nil && s.app.Store.Owns(req.Session) {
			s.respond(req, nil, fmt.Errorf("cannot delete the current session %q (resume or start another session first)", s.app.Store.ID))
			return
		}
		deletedID := req.Session
		if canonical, canonErr := session.CanonicalSessionID(req.Session); canonErr == nil && canonical != "" {
			deletedID = canonical
		}
		queueKeys := s.replayQueueKeysFor(deletedID, req.Session)
		if err := session.DeleteSession(req.Session); err != nil {
			s.respond(req, nil, err)
			return
		}
		s.writeMu.Lock()
		seen := map[string]bool{}
		for _, key := range queueKeys {
			if seen[key] {
				continue
			}
			seen[key] = true
			s.clearReplayQueueLocked(key)
		}
		s.writeMu.Unlock()
		s.respond(req, map[string]any{"deleted": true, "session": req.Session}, nil)
	case "set_tool_mode":
		if err := s.app.SetToolMode(agent.ToolMode(req.Mode)); err != nil {
			s.respond(req, nil, err)
			return
		}
		s.refreshState()
		s.respond(req, map[string]any{"tool_mode": string(s.app.ToolMode())}, nil)
	case "quit":
		if err := s.app.Close(); err != nil {
			s.respond(req, nil, err)
			return
		}
		s.respond(req, map[string]any{"ok": true}, nil)
		s.shutdown()
	case "stop_job":
		if req.JobID == "" {
			s.respond(req, nil, fmt.Errorf("stop_job needs {\"job_id\": id}"))
			return
		}
		res, err := s.app.Cfg.Exec.StopJob(req.JobID)
		if s.app.Store != nil {
			if saved, saveErr := agent.SaveJobResultsMessages(s.app.Store, s.app.Cfg.Exec.Jobs()); saveErr == nil && len(saved) > 0 {
				s.app.History = append(s.app.History, saved...)
			}
		}
		s.refreshState()
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.respond(req, map[string]any{
			"job_id": req.JobID, "text": res.Text,
			"exit_code": res.ExitCode, "output_file": res.OutputFile,
		}, nil)
	case "command":
		out, err := s.runner.RunCommand(ctx, req.Name, req.Message)
		if err != nil {
			s.respond(req, nil, err)
			return
		}
		s.refreshState()
		s.respond(req, map[string]any{"ok": true, "output": out}, nil)
	default:
		s.respond(req, nil, fmt.Errorf("unknown control request %q", req.Type))
	}
}

func (s *Server) pauseReplay() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.replayLog != nil {
		// The same file will be reopened under its new name. Keep this
		// writer and its retry timer if its retained tail cannot be synced.
		if err := s.replayLog.flushPending(nil); err != nil {
			return err
		}
		if err := s.closeReplayLogLocked(); err != nil {
			return err
		}
	}
	s.replayLogID = ""
	s.replayPaused = true
	s.replayRename = true
	return nil
}

// armReplayHandoff commits the outgoing boundary only if the session switch
// succeeds. A rejected resume or steal never calls the hook, so the active
// log stays open and records no false switch.
func (s *Server) armReplayHandoff() {
	if s.app == nil {
		return
	}
	s.app.SetBeforeSessionRelease(func(oldID, newID string) {
		s.sealReplayBoundary(newID)
		s.rebindReplayLog()
	})
}

func (s *Server) disarmReplayHandoff() {
	if s.app == nil {
		return
	}
	s.app.SetBeforeSessionRelease(nil)
}

// sealReplayBoundary writes the outgoing switch marker before the session
// writer is released. to is the destination; an empty id is filled in later.
func (s *Server) sealReplayBoundary(to string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.replayLog == nil || s.replayLogID == "" || s.replayLogID == to {
		return
	}
	from := s.replayLogID
	s.sequence++
	s.replayHandoff = true
	boundary, err := json.Marshal(map[string]any{
		"type": "replay_boundary", "sequence": s.sequence, "connection_id": s.connectionID,
		"from_session": from, "to_session": to,
	})
	if err != nil {
		return
	}
	s.queueBoundaryLocked(from, boundary)
	s.sealedDestination = append([]byte(nil), boundary...)
	s.flushGapLocked(from, nil, false)
	s.drainBoundariesLocked(from, false)
	_ = s.closeReplayLogLocked()
}

func (s *Server) rebindReplayLog() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.replayPaused = false
	renamed := s.replayRename
	s.replayRename = false
	if s.app == nil || s.app.Store == nil {
		s.replayHealth = replayHealthFailed
		s.dropReplayHoldLocked()
		return
	}
	id := s.app.Store.ID
	if s.replayLog != nil && s.replayLogID == id {
		s.flushReplayHoldLocked()
		return
	}
	from := s.replayLogID
	if from == "" {
		from = s.boundReplayID
	}
	if renamed {
		// The file moved. Queues captured before the rename already followed it;
		// this also covers a key that was stored only under the live id.
		oldID := s.replayLogID
		if oldID == "" {
			oldID = s.boundReplayID
		}
		s.moveReplayQueueLocked(oldID, id)
		from = ""
	}
	if s.replayHandoff {
		// sealReplayBoundary already wrote the source copy. The destination copy
		// is kept aside, because that drain removed it from the source queue.
		// A notice emitted before this rebind does not cancel the handoff.
		if len(s.sealedDestination) > 0 {
			var fields map[string]any
			if json.Unmarshal(s.sealedDestination, &fields) == nil {
				if fields["to_session"] == "" {
					fields["to_session"] = id
					if rewritten, mErr := json.Marshal(fields); mErr == nil {
						s.sealedDestination = rewritten
					}
				}
				s.queueBoundaryLocked(id, s.sealedDestination)
			}
			s.sealedDestination = nil
		}
		s.replayHandoff = false
		from = ""
	}
	s.sequence++
	seq := s.sequence
	boundary, bErr := json.Marshal(map[string]any{
		"type": "replay_boundary", "sequence": seq, "connection_id": s.connectionID,
		"from_session": from, "to_session": id,
	})
	if bErr == nil && from != "" && from != id {
		s.queueBoundaryLocked(from, boundary)
		s.queueBoundaryLocked(id, boundary)
	}
	if s.replayLog != nil && from != "" && from != id {
		s.replayLogID = from
		// The session writer was released before this rebind. Another process may
		// already have resumed the file, so this drain must not rotate it.
		s.flushGapLocked(from, nil, true)
		s.drainBoundariesLocked(from, true)
		_ = s.closeReplayLogLocked()
	} else if from != "" && from != id && len(s.pendingBoundaries[from]) > 0 {
		if old, err := openReplayLogExisting(from); err == nil {
			s.replayLog = old
			s.replayLogID = from
			s.flushGapLocked(from, nil, true)
			s.drainBoundariesLocked(from, true)
			_ = s.closeReplayLogLocked()
		}
	} else if s.replayLog != nil {
		_ = s.closeReplayLogLocked()
	}
	log, err := openReplayLog(id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "harness rpc replay log unavailable: %v\n", err)
		s.boundReplayID = id
		s.replayHealth = replayHealthFailed
		s.dropReplayHoldLocked()
		return
	}
	s.replayLog = log
	s.replayLogID = id
	s.boundReplayID = id
	s.drainBoundariesLocked(id, false)
	s.noteOpenHealthLocked()
	s.recoverQueuedLogsLocked()
	s.flushReplayHoldLocked()
}

func (s *Server) queueBoundaryLocked(id string, boundary []byte) {
	if id == "" || len(boundary) == 0 {
		return
	}
	if s.pendingBoundaries == nil {
		s.pendingBoundaries = map[string][][]byte{}
	}
	s.pendingBoundaries[id] = append(s.pendingBoundaries[id], append([]byte(nil), boundary...))
}

// drainBoundariesLocked writes every queued switch marker for id, in order,
// before any later event. A failure leaves that marker and the ones after it
// queued, and the open log stays failed.
func (s *Server) drainBoundariesLocked(id string, preserve bool) bool {
	if s.replayLog == nil || s.replayLogID != id || len(s.pendingBoundaries[id]) == 0 {
		return len(s.pendingBoundaries[id]) == 0
	}
	write := func(boundary []byte) error {
		if preserve {
			return s.replayLog.appendPreserving(boundary, true)
		}
		return s.replayLog.appendRotated(boundary, true, s.connectionID)
	}
	pending := s.pendingBoundaries[id]
	for i, boundary := range pending {
		err := write(boundary)
		if err != nil {
			err = write(boundary)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "harness rpc replay boundary failed: %v\n", err)
			s.noteReplayWriteErrorLocked(err)
			s.pendingBoundaries[id] = append([][]byte(nil), pending[i:]...)
			s.replayHealth = replayHealthFailed
			return false
		}
	}
	delete(s.pendingBoundaries, id)
	return true
}

func (s *Server) noteOpenHealthLocked() {
	id := s.replayLogID
	if s.replayLog == nil {
		s.replayHealth = replayHealthFailed
		return
	}
	if s.replayGaps[id] != nil || len(s.pendingBoundaries[id]) > 0 {
		s.replayHealth = replayHealthFailed
		return
	}
	// The timer can fail or recover without another append. Readers combine
	// its current status with these write and retention diagnostics.
	s.replayHealth = replayHealthOK
}

// Session switches and append retries can retire a descriptor even when
// storage is still failing. Carry those unconfirmed sequences through the
// same session-scoped omission queue as failed writes.
func (s *Server) closeReplayLogLocked() error {
	pending, err := s.replayLog.closeWithPending()
	boundaries := s.pendingBoundaries[s.replayLogID]
	for _, line := range pending {
		data := bytes.TrimSuffix(line, []byte{'\n'})
		if slices.ContainsFunc(boundaries, func(boundary []byte) bool { return bytes.Equal(data, boundary) }) {
			continue // already queued for a synchronous boundary retry
		}
		s.noteOmittedForLocked(s.replayLogID, data)
	}
	s.replayLog = nil
	s.replayLogID = ""
	if err != nil {
		s.replayHealth = replayHealthFailed
	}
	return err
}

func (s *Server) dropReplayHoldLocked() {
	if len(s.replayHold) > 0 {
		fmt.Fprintf(os.Stderr, "harness rpc dropped %d replay events while the log was unavailable\n", len(s.replayHold))
	}
	s.replayHold = nil
}

func (s *Server) flushReplayHoldLocked() {
	lines := s.replayHold
	s.replayHold = nil
	for _, line := range lines {
		s.writeReplayLocked(line, true)
	}
}

func applyApprovalTimeout(s *Server) {
	s.approvalTimeout = time.Duration(config.DefaultApprovalTimeoutSeconds) * time.Second
	if s.app != nil && s.app.Config != nil && s.app.Config.ApprovalTimeoutSeconds != nil {
		secs := int64(*s.app.Config.ApprovalTimeoutSeconds)
		if secs >= 0 && secs <= config.MaxApprovalTimeoutSeconds {
			s.approvalTimeout = time.Duration(secs) * time.Second
		} else {
			msg := fmt.Sprintf("invalid approvalTimeoutSeconds %d (must be between 0 and %d); using %s", secs, config.MaxApprovalTimeoutSeconds, s.approvalTimeout)
			fmt.Fprintf(os.Stderr, "warning: %s\n", msg)
			s.onEvent(agent.Event{Kind: agent.EventNotice, Text: msg})
		}
	}
	if raw := strings.TrimSpace(os.Getenv("HARNESS_APPROVAL_TIMEOUT_SECONDS")); raw != "" {
		secs, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || secs < 0 || secs > config.MaxApprovalTimeoutSeconds {
			msg := fmt.Sprintf("invalid HARNESS_APPROVAL_TIMEOUT_SECONDS %q (must be an integer between 0 and %d); using %s", raw, config.MaxApprovalTimeoutSeconds, s.approvalTimeout)
			fmt.Fprintf(os.Stderr, "warning: %s\n", msg)
			s.onEvent(agent.Event{Kind: agent.EventNotice, Text: msg})
			return
		}
		s.approvalTimeout = time.Duration(secs) * time.Second
	}
}

func rpcDetachGrace() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("HARNESS_RPC_DETACH_GRACE_SECONDS")); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return defaultDetachGrace
}

// rpcOutputPolicy is how a slow client is treated while stdout is still open.
// "drop" (the default) coalesces and drops deltas, then emits output_gap,
// without failing the connection. "disconnect" restores the old behaviour of
// failing the connection once the output bounds are exceeded.
func rpcOutputPolicy() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HARNESS_RPC_OUTPUT_POLICY"))) {
	case outputPolicyDisconnect, "fail", "detach":
		return outputPolicyDisconnect
	default:
		return outputPolicyDrop
	}
}

// rpcDetachCancels reports whether losing stdout should cancel the active
// turn. The default is no: the turn keeps running and persists, and a new
// process replays it. Set HARNESS_RPC_DETACH_CANCEL=1 to cancel after the
// detach grace. "0" and "false" keep the turn running even if a caller set
// the variable empty-adjacent values.
func rpcDetachCancels() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("HARNESS_RPC_DETACH_CANCEL"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func (s *Server) isDetached() bool {
	s.workMu.Lock()
	d := s.detached
	s.workMu.Unlock()
	return d
}

// detach stops accepting new queued turns after stdout fails or the client
// disconnects. Pending dialogs fail immediately: this connection can no
// longer answer them. The active turn is not cancelled. It keeps running and
// persists, and a new process replays the durable log. Set
// HARNESS_RPC_DETACH_CANCEL=1 to cancel that turn after the detach grace
// (HARNESS_RPC_DETACH_GRACE_SECONDS, default five seconds; zero cancels at
// once). A slow client that stays connected never reaches detach: deltas are
// coalesced or dropped first.
func (s *Server) detach() {
	s.workMu.Lock()
	s.detached = true
	if !s.closed {
		s.closed = true
		s.work = nil
		s.steeringTurn = ""
		s.steeringQueue = nil
		s.workReady.Signal()
	}
	s.workMu.Unlock()
	s.failApprovals(agent.ErrApprovalDetached)
	s.failContinuations(agent.ErrApprovalDetached)
	s.failQuestions(agent.ErrApprovalDetached)
	if !s.detachCancels.Load() {
		return
	}
	s.turnMu.Lock()
	active := s.turnCancel != nil
	s.turnMu.Unlock()
	grace := rpcDetachGrace()
	if !active || grace <= 0 {
		s.shutdown()
		return
	}
	time.AfterFunc(grace, func() {
		if !s.isDone() {
			s.shutdown()
		}
	})
}

func (s *Server) shutdown() {
	s.doneOnce.Do(func() { close(s.done) })
	s.workMu.Lock()
	if !s.closed {
		s.closed = true
		s.work = nil
		s.steeringTurn = ""
		s.steeringQueue = nil
		s.workReady.Signal()
	}
	s.workMu.Unlock()
	s.turnMu.Lock()
	if s.turnCancel != nil {
		s.turnAborted = true
		s.turnCancel()
	}
	s.turnMu.Unlock()
	if s.isDetached() {
		s.failApprovals(agent.ErrApprovalDetached)
		s.failContinuations(agent.ErrApprovalDetached)
		s.failQuestions(agent.ErrApprovalDetached)
		return
	}
	s.failApprovals(errShutdown)
	s.failContinuations(errShutdown)
	s.failQuestions(errShutdown)
}

func (s *Server) isDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *Server) feeLabel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.fee
}

// budgetLabel is the budget object shared by get_state, usage and
// agent_settled. The one-time no-cap notice is a separate notice event,
// not a field that repeats on every poll.
type budgetLabel struct {
	Started                 time.Time          `json:"started,omitzero"`
	CostCap                 turnbudget.CostCap `json:"cost_cap"`
	SessionCostCap          turnbudget.CostCap `json:"session_cost_cap"`
	CostCapEnforced         bool               `json:"cost_cap_enforced"`
	SessionCostCapEnforced  bool               `json:"session_cost_cap_enforced"`
	CostCapUnenforcedReason string             `json:"cost_cap_unenforced_reason,omitempty"`
	LowerBound              bool               `json:"lower_bound"`
	CostComplete            bool               `json:"cost_complete"`
	TokensComplete          bool               `json:"tokens_complete"`
	SessionTokensComplete   bool               `json:"session_tokens_complete,omitempty"`
	SessionCostComplete     bool               `json:"session_cost_complete,omitempty"`
	BaselineIncomplete      bool               `json:"baseline_incomplete"`
	UnmeteredAttempts       int                `json:"unmetered_attempts,omitempty"`
	ToolCalls               int64              `json:"tool_calls,omitempty"`
	Limits                  *turnbudget.Limits `json:"limits,omitempty"`
	RecordedCostUSD         float64            `json:"recorded_cost_usd,omitempty"`
	SessionRecordedCostUSD  float64            `json:"session_recorded_cost_usd,omitempty"`
	ReportedTokens          int64              `json:"reported_tokens,omitempty"`
	SessionReportedTokens   int64              `json:"session_reported_tokens,omitempty"`
}

func budgetLabelFrom(state turnbudget.State) *budgetLabel {
	limits := state.Limits
	return &budgetLabel{
		Started:                 state.Started,
		CostCap:                 state.CostCap,
		SessionCostCap:          state.SessionCostCap,
		CostCapEnforced:         state.CostCapEnforced,
		SessionCostCapEnforced:  state.SessionCostCapEnforced,
		CostCapUnenforcedReason: state.CostCapUnenforcedReason,
		LowerBound:              state.LowerBound,
		CostComplete:            state.CostComplete,
		TokensComplete:          state.TokensComplete,
		SessionTokensComplete:   state.SessionTokensComplete,
		SessionCostComplete:     state.SessionCostComplete,
		BaselineIncomplete:      state.BaselineIncomplete,
		UnmeteredAttempts:       state.UnmeteredAttempts,
		ToolCalls:               state.ToolCalls,
		Limits:                  &limits,
		RecordedCostUSD:         state.RecordedCostUSD,
		SessionRecordedCostUSD:  state.SessionRecordedCostUSD,
		ReportedTokens:          state.ReportedTokens,
		SessionReportedTokens:   state.SessionReportedTokens,
	}
}

// budgetStatus is the user-visible enforcement label. cost_cap and
// session_cost_cap are independent: a disabled limit is "none" even when
// the other limit is active. cost_cap_enforced false is not a met cap.
func budgetStatus(st serverState) any {
	if !st.currentCapOK {
		return nil
	}
	return budgetLabelFrom(st.currentCap)
}

func usageJSON(u llm.Usage) *UsageJSON {
	return &UsageJSON{Prompt: u.PromptTokens, Cached: u.CachedTokens, Completion: u.CompletionTokens, Total: u.TotalTokens, Reasoning: u.ReasoningTokens, CacheUsageReported: u.CacheUsageReported, CacheUsageSource: u.CacheUsageSource, CacheReportedPromptTokens: u.CacheReportedPromptTokens}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (s *Server) writeEvent(ev Event) {
	if ev.Session == "" {
		s.mu.Lock()
		ev.Session = s.state.sessionID
		s.mu.Unlock()
	}
	// Notices are asynchronous job/session diagnostics; never stamp them with
	// whichever turn/request/step happens to be active when they fire.
	if ev.Type != "ready" && ev.Type != "error" && ev.Type != "notice" {
		s.turnMu.Lock()
		if ev.TurnID == "" {
			ev.TurnID = s.turnID
		}
		if ev.RequestID == "" {
			ev.RequestID = s.turnRequestID
		}
		if ev.StepID == "" {
			ev.StepID = s.stepID
		}
		s.turnMu.Unlock()
	}
	ev.ConnectionID = s.connectionID
	if ev.Type == "text_delta" || ev.Type == "thinking_delta" {
		if s.output != nil && !s.output.usable() {
			return
		}
		s.writeMu.Lock()
		drop := s.shouldDropDeltaLocked(ev)
		if drop {
			s.noteDeltaDropLocked(len(ev.Text), ev)
		}
		s.writeMu.Unlock()
		if drop {
			return
		}
		if s.output != nil && s.output.pressure() >= deltaCoalesceAt {
			s.coalesceDelta(ev)
			return
		}
	}
	s.writeJSON(ev)
}

func (s *Server) coalesceDelta(ev Event) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.deltaPending && (s.deltaEvent.Type != ev.Type || s.deltaEvent.TurnID != ev.TurnID || s.deltaEvent.StepID != ev.StepID) {
		s.flushDeltaLocked()
	}
	if !s.deltaPending {
		s.deltaPending = true
		s.deltaEvent = ev
		s.deltaEvent.Text = ""
		s.deltaBuf.Reset()
	}
	s.deltaBuf.WriteString(ev.Text)
	if s.deltaBuf.Len() >= 32<<10 {
		s.flushDeltaLocked()
		return
	}
	if s.deltaTimer == nil {
		s.deltaTimer = time.AfterFunc(25*time.Millisecond, s.flushDelta)
	}
}

func (s *Server) flushDelta() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.flushDeltaLocked()
}

func (s *Server) flushDeltaLocked() {
	if s.deltaTimer != nil {
		s.deltaTimer.Stop()
		s.deltaTimer = nil
	}
	if !s.deltaPending {
		return
	}
	ev := s.deltaEvent
	ev.Text = s.deltaBuf.String()
	s.deltaBuf.Reset()
	s.deltaPending = false
	// The client is still behind. Keep the merged text and count it as a gap
	// instead of queueing another frame the reader cannot take. A slow client
	// that stays connected is not a reason to fail the turn.
	if s.shouldDropDeltaLocked(ev) {
		s.noteDeltaDropLocked(len(ev.Text), ev)
		return
	}
	s.writeFrameLocked(ev)
}

// shouldDropDeltaLocked reports whether a delta must be omitted instead of
// queued. Disconnect mode does not drop: the enqueue applies that policy and
// fails the connection. The size is the text plus a small envelope, so a
// multi-megabyte delta is not treated as if it were 64 KiB.
func (s *Server) shouldDropDeltaLocked(ev Event) bool {
	if !isStreamingDelta(ev) {
		return false
	}
	if s.output == nil || !s.output.usable() || s.output.disconnectOnSaturation() {
		return false
	}
	if len(s.heldOut) > 0 {
		return true
	}
	return !s.output.canAdmit(deltaWireSize(ev), false)
}

func deltaWireSize(ev Event) int {
	n := len(ev.Text) + 512
	if n > maxOutputFrameBytes {
		return maxOutputFrameBytes + 1
	}
	return n
}

func (s *Server) noteDeltaDropLocked(n int, ev Event) {
	if n <= 0 {
		return
	}
	if s.gap == nil {
		s.gap = &outputGap{turn: ev.TurnID, request: ev.RequestID, step: ev.StepID, session: ev.Session, connection: ev.ConnectionID}
	}
	s.gap.dropped += n
}

type outputGap struct {
	dropped    int
	turn       string
	request    string
	step       string
	session    string
	connection string
}

func (s *Server) respond(req Request, data map[string]any, err error) {
	resp := Response{ID: req.ID, Type: "response", Data: data}
	if err != nil {
		resp.Type = "error"
		resp.Error = err.Error()
		resp.Data = nil
	}
	s.writeJSON(resp)
}

// writeJSON serializes frames without holding the read-only state lock.
func (s *Server) writeJSON(v any) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.flushDeltaLocked()
	s.writeFrameLocked(v)
}

// writeFrameLocked commits an event to the durable log, then queues it for
// stdout. A delta that does not fit is not committed: it becomes part of the
// pending output_gap. Anything else is committed even when stdout is full or
// already dead, and the encoded bytes wait in heldOut until they can be written
// in order.
func (s *Server) writeFrameLocked(v any) bool {
	s.flushHeldLocked()
	if isStreamingDelta(v) && s.shouldDropDeltaLocked(v.(Event)) {
		s.noteDeltaDropLocked(len(v.(Event).Text), v.(Event))
		return false
	}
	if s.gap != nil && (gapBefore(v) || s.responseFollowsGapLocked(v)) {
		// The gap goes out on its own when the following frame is too large for
		// both of them to share the reserve. A response goes first only when the
		// reserve cannot hold both; otherwise the gap precedes it.
		s.commitGapLocked()
	}
	return s.commitAndSendLocked(v)
}

// responseFollowsGapLocked reports whether this response should wait for the
// pending gap. It waits when both fit, or when the response itself cannot go
// out yet, so the gap stays ahead of it in the hold queue.
func (s *Server) responseFollowsGapLocked(v any) bool {
	resp, ok := v.(Response)
	if !ok || s.gap == nil || s.output == nil || !s.output.usable() {
		return false
	}
	if len(s.heldOut) > 0 || !s.output.canAdmit(s.responseSizeLocked(resp), true) {
		return true
	}
	gapLine, err1 := encodeLine(gapEvent(*s.gap))
	resp.Sequence = s.sequence + 2
	replyLine, err2 := encodeLine(resp)
	if err1 != nil || err2 != nil || len(gapLine) > maxOutputFrameBytes || len(replyLine) > maxOutputFrameBytes {
		return false
	}
	return s.output.canAdmitTwo(len(gapLine), len(replyLine))
}

func (s *Server) responseSizeLocked(resp Response) int {
	resp.Sequence = s.sequence + 1
	line, err := encodeLine(resp)
	if err != nil {
		return maxOutputFrameBytes + 1
	}
	return len(line)
}

func isStreamingDelta(v any) bool {
	ev, ok := v.(Event)
	return ok && (ev.Type == "text_delta" || ev.Type == "thinking_delta")
}

// commitGapLocked records the pending gap and queues it ahead of the next
// frame. The marker is in the durable log even if stdout cannot take it yet.
func (s *Server) commitGapLocked() {
	if s.gap == nil {
		return
	}
	g := *s.gap
	frame, ok := s.commitLocked(gapEvent(g))
	if !ok {
		// Nothing was recorded. Leave the pending gap for the next attempt.
		return
	}
	// The marker is in the durable log. Do not restore it if stdout then
	// refuses the frame: the next lifecycle event would record it again.
	s.gap = nil
	s.sendCommittedLocked(frame)
}

func (s *Server) commitAndSendLocked(v any) bool {
	frame, ok := s.commitLocked(v)
	if !ok {
		return false
	}
	return s.sendCommittedLocked(frame)
}

func (s *Server) sendCommittedLocked(frame wireFrame) bool {
	if s.output == nil {
		_, _ = s.out.Write(frame.data)
		return true
	}
	if !s.output.usable() {
		// The durable record is already committed. There is no live stdout left
		// to catch up, so do not keep a retry timer alive.
		return true
	}
	if len(s.heldOut) > 0 || !s.output.canAdmit(len(frame.data), frame.critical) {
		if s.holdFrameLocked(frame) {
			return true
		}
		return s.refuseUndeliveredLocked(frame)
	}
	if s.enqueueFrameLocked(frame) {
		return true
	}
	if s.holdFrameLocked(frame) {
		return true
	}
	return s.refuseUndeliveredLocked(frame)
}

// commitLocked assigns the sequence and, for an event, writes the durable
// record. A streaming delta that does not fit is not assigned a sequence.
func (s *Server) commitLocked(v any) (wireFrame, bool) {
	s.sequence++
	seq := s.sequence
	switch value := v.(type) {
	case Event:
		value.Sequence = seq
		v = value
	case Response:
		value.Sequence = seq
		v = value
	}
	b, err := encodeLine(v)
	if err != nil {
		s.sequence--
		if s.output != nil {
			s.output.fail(fmt.Errorf("encode rpc output: %w", err))
		}
		return wireFrame{}, false
	}
	_, isEvent := v.(Event)
	critical := !isEvent || criticalEventType(eventTypeOf(v))
	if isEvent && isStreamingDelta(v) && s.output != nil && !s.output.canAdmit(len(b), false) {
		s.sequence--
		if s.output.disconnectOnSaturation() {
			s.output.fail(errOutputBackpressure)
			return wireFrame{}, false
		}
		s.noteDeltaDropLocked(len(v.(Event).Text), v.(Event))
		return wireFrame{}, false
	}
	if isEvent {
		s.retainReplayEvent(b[:len(b)-1])
	} else if len(b) > maxOutputFrameBytes {
		// A response larger than one frame can never be written. Say so with a
		// small error instead of parking it at the head of the hold queue.
		resp, _ := v.(Response)
		short, err := encodeLine(Response{ID: resp.ID, Type: "error", Sequence: seq, Error: "response exceeds the output frame limit"})
		if err != nil || len(short) > maxOutputFrameBytes {
			short, err = encodeLine(Response{Type: "error", Sequence: seq, Error: "response exceeds the output frame limit"})
		}
		if err != nil || len(short) > maxOutputFrameBytes {
			return wireFrame{}, false
		}
		b = short
	}
	return wireFrame{data: b, critical: critical, reply: !isEvent, gap: isEvent && eventTypeOf(v) == "output_gap"}, true
}

func (s *Server) enqueueFrameLocked(frame wireFrame) bool {
	if frame.critical {
		return s.output.enqueueCritical(frame.data)
	}
	return s.output.enqueueNormal(frame.data)
}

// holdFrameLocked queues a frame for a later stdout write. The hold shares
// one 16 MiB budget. Ordinary events already stored for replay may be dropped
// to stay inside it. A response, output_gap, or critical lifecycle frame is
// never dropped; if it does not fit, the caller fails the connection.
func (s *Server) holdFrameLocked(frame wireFrame) bool {
	if len(frame.data) > maxOutputFrameBytes || len(frame.data) > maxHeldBytes {
		return false
	}
	if s.heldBytes+len(frame.data) > maxHeldBytes {
		s.compactHeldLocked(len(frame.data))
	}
	if s.heldBytes+len(frame.data) > maxHeldBytes {
		if frame.reply || frame.gap || frame.critical {
			return false
		}
		return true
	}
	s.heldOut = append(s.heldOut, frame)
	s.heldBytes += len(frame.data)
	s.armHeldTimerLocked()
	return true
}

// compactHeldLocked drops ordinary replayable events, oldest first, in one
// pass. Replies, gaps, and critical lifecycle frames stay.
func (s *Server) compactHeldLocked(need int) {
	drop := s.heldBytes + need - maxHeldBytes
	if drop <= 0 {
		return
	}
	kept := make([]wireFrame, 0, s.heldLen())
	n := 0
	for _, old := range s.heldOut[s.heldHead:] {
		if drop > 0 && !old.reply && !old.gap && !old.critical {
			drop -= len(old.data)
			continue
		}
		kept = append(kept, old)
		n += len(old.data)
	}
	s.heldOut = kept
	s.heldHead = 0
	s.heldBytes = n
}

func (s *Server) drainHeldLocked() error {
	// Replies are not the only frames the client still needs. A gap and the
	// lifecycle events behind it are in this queue too, so keep going until the
	// queue is empty or the deadline passes.
	deadline := time.Now().Add(outputDrainTimeout)
	for s.heldLen() > 0 && time.Now().Before(deadline) {
		before := s.heldLen()
		s.flushHeldLocked()
		if s.heldLen() == 0 {
			break
		}
		if s.heldLen() == before && s.output != nil && !s.output.usable() {
			break
		}
		s.writeMu.Unlock()
		time.Sleep(5 * time.Millisecond)
		s.writeMu.Lock()
	}
	if s.heldTimer != nil {
		s.heldTimer.Stop()
		s.heldTimer = nil
	}
	if s.protectedHeldLocked() {
		return fmt.Errorf("rpc output drain timed out: %w", errOutputBackpressure)
	}
	return nil
}

// outputDrainTimeout is how long shutdown waits for a held response to reach
// the writer. Tests shorten it. The production value matches the write timeout.
var outputDrainTimeout = outputWriteTimeout

func (s *Server) protectedHeldLocked() bool {
	for _, frame := range s.heldOut {
		if frame.reply || frame.gap || frame.critical {
			return true
		}
	}
	return false
}

func (s *Server) refuseUndeliveredLocked(frame wireFrame) bool {
	if (frame.reply || frame.gap || frame.critical) && s.output != nil && s.output.usable() {
		s.output.fail(fmt.Errorf("rpc output hold is full: %w", errOutputBackpressure))
	}
	return false
}

func (s *Server) armHeldTimerLocked() {
	if s.outputDone || s.heldTimer != nil || (s.output != nil && !s.output.usable()) {
		return
	}
	s.heldTimer = time.AfterFunc(10*time.Millisecond, s.flushHeldAsync)
}

func (s *Server) flushHeldAsync() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.heldTimer = nil
	if s.outputDone {
		return
	}
	if s.output != nil && !s.output.usable() {
		s.heldOut = nil
		s.heldHead = 0
		s.heldBytes = 0
		return
	}
	s.flushHeldLocked()
	if len(s.heldOut) > 0 {
		s.armHeldTimerLocked()
	}
}

func (s *Server) flushHeldLocked() {
	if s.output != nil && !s.output.usable() {
		s.heldOut = nil
		s.heldHead = 0
		s.heldBytes = 0
		return
	}
	for s.heldLen() > 0 {
		frame := s.heldOut[s.heldHead]
		if len(frame.data) > maxOutputFrameBytes {
			s.popHeldLocked()
			continue
		}
		if s.output != nil && !s.output.canAdmit(len(frame.data), frame.critical) {
			return
		}
		if s.output != nil && !s.enqueueFrameLocked(frame) {
			return
		}
		if s.output == nil {
			_, _ = s.out.Write(frame.data)
		}
		s.popHeldLocked()
	}
}

func (s *Server) heldLen() int {
	if s.heldHead >= len(s.heldOut) {
		return 0
	}
	return len(s.heldOut) - s.heldHead
}

// popHeldLocked drops the oldest held frame in constant time and releases its
// buffer. The dead prefix is reclaimed once it is half the slice.
func (s *Server) popHeldLocked() {
	if s.heldHead >= len(s.heldOut) {
		return
	}
	s.heldBytes -= len(s.heldOut[s.heldHead].data)
	if s.heldBytes < 0 {
		s.heldBytes = 0
	}
	s.heldOut[s.heldHead] = wireFrame{}
	s.heldHead++
	if s.heldHead == len(s.heldOut) {
		s.heldOut = nil
		s.heldHead = 0
		return
	}
	if s.heldHead > 64 && s.heldHead*2 >= len(s.heldOut) {
		s.heldOut = append([]wireFrame(nil), s.heldOut[s.heldHead:]...)
		s.heldHead = 0
	}
}

type wireFrame struct {
	data     []byte
	critical bool
	reply    bool // a response, which replay cannot reconstruct
	gap      bool // output_gap; never evicted ahead of a later lifecycle frame
}

// gapBefore reports whether this frame is a boundary the client must not see
// before learning that deltas were omitted. Streaming deltas themselves are
// not a boundary: the marker follows the dropped run, ahead of the next
// lifecycle or response frame. A response may still go out first when the
// reserve cannot hold the gap and the response together; the gap then
// precedes the next lifecycle event.
func gapBefore(v any) bool {
	if isStreamingDelta(v) {
		return false
	}
	ev, ok := v.(Event)
	return ok && ev.Type != "output_gap"
}

func gapEvent(g outputGap) Event {
	return Event{
		Type: "output_gap", Count: g.dropped, TurnID: g.turn, RequestID: g.request, StepID: g.step,
		Session: g.session, ConnectionID: g.connection,
		Text: "output skipped streaming deltas while the client was behind",
	}
}

func eventTypeOf(v any) string {
	ev, ok := v.(Event)
	if !ok {
		return ""
	}
	return ev.Type
}

var (
	errReplayFrameLimit = errors.New("replay page cannot fit the output frame limit")
	errReplayDeferred   = errors.New("replay deferred: output has no room for this page")
)

// writeReplayPage sends one replay response only when the encoded page fits
// both the frame cap and the bytes still waiting on stdout. It does not
// detach the connection when the page does not fit; the caller returns an
// error the client can retry or skip.
func (s *Server) writeReplayPage(req Request, page replayPage) error {
	return s.writeSizedResponse(req, page)
}

func (s *Server) writeSizedResponse(req Request, data any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// Held frames are already committed. Send the ones that fit before judging
	// whether this page still has room, so the check and the enqueue see the
	// same queue.
	s.flushHeldLocked()
	// First check whether the response fits maxOutputFrameBytes at s.sequence+1
	// before letting temporary queue pressure defer it.
	resp1 := Response{ID: req.ID, Type: "response", Sequence: s.sequence + 1, Data: data}
	line1, err := encodeLine(resp1)
	if err != nil || len(line1) > maxOutputFrameBytes {
		return errReplayFrameLimit
	}
	if len(s.heldOut) > 0 || (s.output != nil && !s.output.canAdmit(len(line1), true)) {
		return errReplayDeferred
	}
	resp := Response{ID: req.ID, Type: "response", Data: data}
	resp.Sequence = s.nextResponseSeqLocked(resp)
	line, err := encodeLine(resp)
	if err != nil || len(line) > maxOutputFrameBytes {
		return errReplayFrameLimit
	}
	if s.output != nil && !s.output.canAdmit(len(line), true) {
		return errReplayDeferred
	}
	if !s.writeFrameLocked(Response{ID: req.ID, Type: "response", Data: data}) {
		return errReplayDeferred
	}
	return nil
}

// retainReplayEvent records an encoded event while writeMu is held.
// An oversized event is skipped by itself. Earlier history stays replayable,
// and the sequence is reported as a gap rather than clearing the buffer.
// Non-critical deltas never displace a retained lifecycle event.
func (s *Server) retainReplayEvent(data []byte) {
	copied := append([]byte(nil), data...)
	critical := criticalReplayType(copied)
	if len(copied) > maxReplayEventSize {
		s.noteEvicted(s.sequence)
		s.skippedSeqs = append(s.skippedSeqs, s.sequence)
		s.appendReplayLocked(s.omissionMarker(len(copied)), true)
		return
	}
	incoming := replayEvent{sequence: s.sequence, data: copied, critical: critical}
	var evicted uint64
	s.eventHistory, s.replayBytes, evicted = admitReplayEvent(s.eventHistory, s.replayBytes, incoming)
	s.noteEvicted(evicted)
	s.appendReplayLocked(copied, critical)
}

func (s *Server) noteEvicted(seq uint64) {
	if seq > s.evictedSeq {
		s.evictedSeq = seq
	}
}

func replayLineSequence(data []byte, fallback uint64) uint64 {
	var head struct {
		Sequence uint64 `json:"sequence"`
	}
	if json.Unmarshal(data, &head) == nil && head.Sequence > 0 {
		return head.Sequence
	}
	return fallback
}

func (s *Server) omissionMarker(size int) []byte {
	marker, err := json.Marshal(map[string]any{
		"sequence": s.sequence, "connection_id": s.connectionID,
		"type": "replay_omitted", "bytes": size,
	})
	if err != nil {
		return nil
	}
	return marker
}

func (s *Server) appendReplayLocked(data []byte, sync bool) {
	if len(data) == 0 {
		return
	}
	if s.replayPaused {
		s.replayHold = append(s.replayHold, append([]byte(nil), data...))
		return
	}
	s.writeReplayLocked(data, sync)
}

func (s *Server) gapForLocked(id string) *replayGap {
	if id == "" {
		return nil
	}
	if s.replayGaps == nil {
		s.replayGaps = map[string]*replayGap{}
	}
	g := s.replayGaps[id]
	if g == nil {
		g = &replayGap{seen: make(map[replayOmission]bool)}
		s.replayGaps[id] = g
	}
	return g
}

func (s *Server) noteOmittedForLocked(id string, data []byte) {
	g := s.gapForLocked(id)
	if g == nil {
		return
	}
	if len(g.payload) == 0 {
		g.payload = append([]byte(nil), data...)
	}
	var head replayHead
	if json.Unmarshal(data, &head) != nil || head.Sequence == 0 {
		return
	}
	if head.ConnectionID == "" {
		head.ConnectionID = s.connectionID
	}
	item := replayOmission{seq: head.Sequence, conn: head.ConnectionID}
	if !g.seen[item] {
		g.seen[item] = true
		g.items = append(g.items, item)
	}
}

func replayOmittedMarker(item replayOmission) ([]byte, error) {
	return json.Marshal(map[string]any{
		"type": "replay_omitted", "sequence": item.seq, "connection_id": item.conn,
	})
}

func (s *Server) flushGapLocked(id string, next []byte, preserve bool) bool {
	if s.replayGaps == nil || s.replayLog == nil || id == "" || s.replayLogID != id {
		return true
	}
	g := s.replayGaps[id]
	if g == nil || len(g.payload) == 0 || g.isSingleRetry(next) {
		return true
	}
	conn := s.connectionID
	var head struct {
		ConnectionID string `json:"connection_id"`
	}
	if json.Unmarshal(g.payload, &head) == nil && head.ConnectionID != "" {
		conn = head.ConnectionID
	}
	seqs := g.items
	if len(seqs) == 0 {
		if seq := replayLineSequence(g.payload, 0); seq > 0 {
			seqs = []replayOmission{{seq: seq, conn: conn}}
		}
	}
	for _, item := range seqs {
		who := item.conn
		if who == "" {
			who = conn
		}
		marker, mErr := replayOmittedMarker(replayOmission{seq: item.seq, conn: who})
		if mErr != nil {
			return false
		}
		var err error
		if preserve {
			err = s.replayLog.appendPreserving(marker, true)
		} else {
			err = s.replayLog.appendRotated(marker, true, conn)
		}
		if err != nil {
			return false
		}
	}
	delete(s.replayGaps, id)
	return true
}

func (s *Server) writeReplayLocked(data []byte, sync bool) {
	if len(data) == 0 {
		return
	}
	if s.replayLog == nil || s.replayLogID == "" {
		if s.replayHealth == replayHealthFailed {
			s.retryReplayLogLocked()
		}
		if s.replayLog == nil || s.replayLogID == "" {
			id := s.boundReplayID
			if id == "" {
				id = s.replayLogID
			}
			s.noteOmittedForLocked(id, data)
			s.replayHealth = replayHealthFailed
			return
		}
	}
	if !s.drainBoundariesLocked(s.replayLogID, false) {
		s.noteOmittedForLocked(s.replayLogID, data)
		s.replayHealth = replayHealthFailed
		return
	}
	if !s.flushGapLocked(s.replayLogID, data, false) {
		s.noteOmittedForLocked(s.replayLogID, data)
		s.replayHealth = replayHealthFailed
		return
	}
	g := s.replayGaps[s.replayLogID]
	if g != nil && len(g.payload) > 0 && !bytes.Equal(g.payload, data) {
		s.noteOmittedForLocked(s.replayLogID, data)
		s.replayHealth = replayHealthFailed
		return
	}
	if err := s.replayLog.appendRotated(data, sync, s.connectionID); err != nil {
		if errors.Is(err, errReplaySync) {
			s.noteOpenHealthLocked()
			return
		}
		if errors.Is(err, errReplayLogFull) {
			// The event itself did not fit. Record the gap for this connection and
			// keep the log writable for a later, smaller event.
			marker, mErr := json.Marshal(map[string]any{
				"type": "replay_capped", "sequence": replayLineSequence(data, s.sequence), "connection_id": s.connectionID,
			})
			if mErr == nil {
				_ = s.replayLog.append(marker, true)
			}
			s.replayHealth = replayHealthCapped
			fmt.Fprintf(os.Stderr, "harness rpc replay log reached its %d byte cap; the latest connection stays readable\n", replayLogByteCap)
			return
		}
		s.noteReplayWriteErrorLocked(err)
		if s.replayLog.syncFailed.Load() {
			// This append failed before admission while an earlier batch still
			// needs repair. Keep its timer and queue the new event's gap.
			s.noteOmittedForLocked(s.replayLogID, data)
			return
		}
		left := s.replayLog.failWrites
		_ = s.closeReplayLogLocked()
		if !s.retryReplayLogLocked() {
			s.noteOmittedForLocked(s.boundReplayID, data)
			s.replayHealth = replayHealthFailed
			return
		}
		s.replayLog.failWrites += left
		if err := s.replayLog.appendRotated(data, sync, s.connectionID); err != nil {
			if errors.Is(err, errReplaySync) {
				s.noteOpenHealthLocked()
				return
			}
			if errors.Is(err, errReplayLogFull) {
				s.replayHealth = replayHealthCapped
				return
			}
			s.noteReplayWriteErrorLocked(err)
			s.noteOmittedForLocked(s.replayLogID, data)
			_ = s.closeReplayLogLocked()
			s.replayHealth = replayHealthFailed
			return
		}
		if s.replayGaps[s.replayLogID].isSingleRetry(data) {
			delete(s.replayGaps, s.replayLogID)
		}
		s.replayHealth = replayHealthFailed
		return
	}
	if s.replayGaps[s.replayLogID].isSingleRetry(data) {
		delete(s.replayGaps, s.replayLogID)
	}
	s.noteOpenHealthLocked()
	s.recoverQueuedLogsLocked()
}

func (s *Server) noteReplayWriteErrorLocked(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, errReplayLogFull) {
		s.replayHealth = replayHealthCapped
		fmt.Fprintf(os.Stderr, "harness rpc replay log reached its %d byte cap; the latest connection stays readable\n", replayLogByteCap)
		return
	}
	s.replayHealth = replayHealthFailed
	fmt.Fprintf(os.Stderr, "harness rpc replay log write failed: %v\n", err)
}

// retryReplayLogLocked reopens the current session's log after a write
// failure. writeMu is already held. It returns false when the log stays closed.
func (s *Server) retryReplayLogLocked() bool {
	if s.app == nil || s.app.Store == nil || s.replayPaused {
		return false
	}
	id := s.app.Store.ID
	log, err := openReplayLog(id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "harness rpc replay log unavailable: %v\n", err)
		s.replayHealth = replayHealthFailed
		return false
	}
	s.replayLog = log
	s.replayLogID = id
	s.boundReplayID = id
	if !s.drainBoundariesLocked(id, false) {
		s.replayHealth = replayHealthFailed
		return false
	}
	s.noteOpenHealthLocked()
	return true
}

func criticalReplayType(data []byte) bool {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return false
	}
	return criticalEventType(head.Type)
}

// criticalEventType is the lifecycle set that keeps a reserved output lane
// and is never displaced by a delta. output_gap is included so the marker for
// dropped deltas is not itself dropped.
func criticalEventType(typ string) bool {
	switch typ {
	case "turn_started", "tool_start", "subtask_started", "tool_end", "approval_request", "continuation_request", "question_request", "agent_settled", "output_gap", "step_discard":
		return true
	default:
		return false
	}
}

// admitReplayEvent applies the replay window to one retained event.
// Critical lifecycle events displace the oldest non-critical event. A
// non-critical event is dropped itself before it displaces a lifecycle event.
// The returned sequence is the highest event removed, never a regression.
func admitReplayEvent(events []replayEvent, bytes int, ev replayEvent) ([]replayEvent, int, uint64) {
	var evicted uint64
	note := func(seq uint64) {
		if seq > evicted {
			evicted = seq
		}
	}
	dropAt := func(i int) {
		note(events[i].sequence)
		bytes -= len(events[i].data)
		events[i] = replayEvent{}
		events = append(events[:i], events[i+1:]...)
	}
	// Prefer dropping non-critical history when either cap would be exceeded.
	needsRoom := func() bool {
		return len(events) >= maxReplayEvents || (len(events) > 0 && bytes+len(ev.data) > maxReplayBytes)
	}
	for needsRoom() {
		dropped := false
		for i, item := range events {
			if item.critical {
				continue
			}
			dropAt(i)
			dropped = true
			break
		}
		if dropped {
			continue
		}
		if ev.critical && len(events) > 0 {
			dropAt(0)
			continue
		}
		return events, bytes, ev.sequence
	}
	if len(ev.data) > maxReplayBytes {
		return events, bytes, ev.sequence
	}
	events = append(events, ev)
	bytes += len(ev.data)
	return events, bytes, evicted
}
