// Command velorax is the CLI & RPC agent engine: -p print mode, interactive REPL,
// --resume, and --rpc JSONL server.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"

	"velorax/internal/agent"
	"velorax/internal/app"
	"velorax/internal/input"
	"velorax/internal/llm"
	"velorax/internal/rpc"
	"velorax/internal/session"
)

// version and commit are set at release build time via -ldflags.
var (
	version = "dev"
	commit  = ""
)

const maxPipedStdinBytes = 256 << 10

func versionString() string {
	if commit != "" {
		return fmt.Sprintf("velorax %s (%s)", version, commit)
	}
	return "velorax " + version
}

func main() {
	var (
		printMode     = flag.String("p", "", "print mode: run one task and exit (use '-' to read task from stdin; piped stdin is appended as context)")
		outputFormat  = flag.String("output-format", "text", "print mode output format: text or json")
		viewSessionID = flag.String("view-session", "", "read a session as JSONL without opening a writer or loading providers")
		rpcMode       = flag.Bool("rpc", false, "RPC mode: JSONL over stdin/stdout for a GUI (see README); stdout carries protocol data only")
		showVersion   = flag.Bool("version", false, "print version and exit")
		doctorMode    = flag.Bool("doctor", false, "check configuration, providers, sandbox, and local tool dependencies")
	)
	cf := app.RegisterCommonFlags(flag.CommandLine)
	flag.Parse()
	if *showVersion {
		fmt.Println(versionString())
		return
	}
	if *doctorMode {
		if err := runDoctor(os.Stdout, *cf.Root, *cf.Config); err != nil {
			fatal(err)
		}
		return
	}
	outFmt := strings.ToLower(strings.TrimSpace(*outputFormat))
	if outFmt != "text" && outFmt != "json" {
		fatal(fmt.Errorf("invalid -output-format %q: use text or json", *outputFormat))
	}
	if outFmt == "json" && *printMode == "" {
		fatal(fmt.Errorf("-output-format json requires -p"))
	}
	if flag.NArg() > 0 {
		if *printMode != "" {
			fatal(fmt.Errorf("unexpected positional argument %q in print mode\nusage: velorax -root /path/to/project -p \"your task\"", flag.Arg(0)))
		}
	}
	if *viewSessionID != "" {
		if *rpcMode || *printMode != "" || *cf.Resume != "" || *cf.SessionID != "" || *cf.RebindSession || len(cf.Files) > 0 {
			fatal(fmt.Errorf("--view-session conflicts with --rpc, -p, --resume, --session and -attach"))
		}
		if err := viewSession(os.Stdout, *viewSessionID); err != nil {
			fatal(err)
		}
		return
	}

	if *rpcMode && *printMode != "" {
		fatal(fmt.Errorf("--rpc conflicts with -p"))
	}

	var printPrompt string
	if *printMode != "" {
		var err error
		printPrompt, err = resolvePrintPrompt(*printMode, os.Stdin)
		if err != nil {
			fatal(err)
		}
	}

	startupCtx, stopStartup := app.StartupInterruptContext()
	params := cf.Params()
	params.Headless = *printMode != ""
	params.DisableBackground = *printMode != ""
	a, err := app.SetupContext(startupCtx, params)
	stopStartup()
	if err != nil {
		fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			fatal(err)
		}
	}()

	runner := &app.Runner{App: a, Print: func(format string, args ...any) {
		fmt.Printf(format+"\n", args...)
	}}

	// RPC mode: the server owns the event stream and the approval
	// bridge; usage lines and diagnostics go to stderr so stdout
	// stays pure JSONL. Nothing is printed here at all.
	if *rpcMode {
		runner.Print = func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		}
		if err := rpc.Run(a, runner, os.Stdin, os.Stdout); err != nil {
			_ = a.Close()
			fatal(err)
		}
		return
	}

	ctx := context.Background()
	if *printMode != "" && outFmt == "json" {
		if runPrintJSON(ctx, a, runner, printPrompt, os.Stdout) != nil {
			if err := a.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "close session jobs: %v\n", err)
			}
			os.Exit(1)
		}
		return
	}

	if !a.WorkspaceTrusted {
		fmt.Fprintln(os.Stderr, "Workspace untrusted: project config and plugins disabled. Use --workspace-trust trust to enable them.")
	}
	if a.ResumedMessage != "" {
		fmt.Println(a.ResumedMessage)
	}

	a.SetOnEvent(newCLIEventRenderer(os.Stdout, *printMode == ""))
	fmt.Println(startupBanner(a))

	if *printMode != "" {
		runner.Handle(ctx, printPrompt)
		if runner.LastErr != nil {
			if err := a.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "close session jobs: %v\n", err)
			}
			os.Exit(1)
		}
		return
	}

	runREPL(a, runner)
}

func runPrintJSON(ctx context.Context, a *app.App, runner *app.Runner, prompt string, w io.Writer) error {
	runner.Print = func(string, ...any) {}
	var mu sync.Mutex
	var streamed strings.Builder
	var finalText string
	var finalUsage llm.Usage
	var terminalReason agent.TerminalReason
	var taskOutcome agent.TaskOutcome
	a.SetOnEvent(func(ev agent.Event) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Kind {
		case agent.EventTextDelta:
			streamed.WriteString(ev.Text)
		case agent.EventDone, agent.EventError:
			if ev.Text != "" {
				finalText = ev.Text
			}
			finalUsage = ev.Usage
			if ev.TerminalReason != "" {
				terminalReason = ev.TerminalReason
			}
			if ev.TaskOutcome != "" {
				taskOutcome = ev.TaskOutcome
			}
		}
	})
	runner.Handle(ctx, prompt)
	if finalText == "" {
		finalText = streamed.String()
	}
	out := printJSONResult{
		Session:        a.Store.ID,
		Model:          a.Cfg.Client.Model,
		API:            a.Cfg.Client.API,
		Text:           finalText,
		TerminalReason: string(terminalReason),
		TaskOutcome:    string(taskOutcome),
		Usage:          finalUsage,
	}
	if runner.LastErr != nil {
		out.Error = runner.LastErr.Error()
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(out)
	return runner.LastErr
}

// replInterrupter routes Ctrl+C to the active turn when busy, or cancels the
// REPL loop cleanly when idle at the prompt.
type replInterrupter struct {
	mu         sync.Mutex
	turnCancel context.CancelFunc
	replCancel context.CancelFunc
	out        io.Writer
}

func (r *replInterrupter) beginTurn(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	r.mu.Lock()
	r.turnCancel = cancel
	r.mu.Unlock()
	return ctx, func() {
		r.mu.Lock()
		r.turnCancel = nil
		r.mu.Unlock()
		cancel()
	}
}

func (r *replInterrupter) interrupt() (cancelledTurn bool) {
	r.mu.Lock()
	tc := r.turnCancel
	rc := r.replCancel
	r.mu.Unlock()
	if tc != nil {
		if r.out != nil {
			fmt.Fprintln(r.out, "\n[cancelled turn — returning to prompt]")
		}
		tc()
		return true
	}
	if rc != nil {
		rc()
	}
	return false
}

func runREPL(a *app.App, runner *app.Runner) {
	fmt.Println("Type a task, /help for commands, /status for session info, /todo for tasks, /undo to revert last turn's edits, or /quit to exit.")
	scanner := input.New(os.Stdin)
	defer scanner.Close()
	a.Cfg.Ask = askFromScanner(scanner)
	a.Cfg.ConfirmContinuation = confirmContinuationFromScanner(scanner)
	a.Cfg.AskQuestion = askQuestionFromScanner(scanner)

	replCtx, replCancel := context.WithCancel(context.Background())
	defer replCancel()
	intr := &replInterrupter{replCancel: replCancel, out: os.Stderr}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt)
	stopSig := make(chan struct{})
	defer func() {
		signal.Stop(sigCh)
		close(stopSig)
	}()
	go func() {
		for {
			select {
			case <-sigCh:
				intr.interrupt()
			case <-stopSig:
				return
			}
		}
	}()

	for {
		fmt.Print("> ")
		line, err := scanner.Read(replCtx)
		if err != nil {
			break
		}
		turnCtx, endTurn := intr.beginTurn(replCtx)
		quit := runner.Handle(turnCtx, strings.TrimSpace(line))
		endTurn()
		if quit {
			break
		}
	}
}

func newCLIEventRenderer(out io.Writer, interactiveNotices bool) func(agent.Event) {
	var mu sync.Mutex
	var textPending bool
	return func(ev agent.Event) {
		mu.Lock()
		defer mu.Unlock()
		if ev.SubtaskID != "" && (ev.Kind == agent.EventLLMRequest || ev.Kind == agent.EventStepUsage) {
			return
		}
		if ev.Kind == agent.EventTextDelta {
			fmt.Fprint(out, ev.Text)
			textPending = true
			return
		}
		if textPending {
			fmt.Fprintln(out)
			textPending = false
		}
		switch ev.Kind {
		case agent.EventApprovalReview:
			fmt.Fprintf(out, "[approval] %s: %s\n", ev.ToolName, ev.Text)
		case agent.EventStopBlocked:
			fmt.Fprintf(out, "stop hook blocked the turn end: %s\n", ev.Text)
		case agent.EventStepRetry:
			fmt.Fprintf(out, "… LLM call failed, retrying: %s\n", ev.Text)
		case agent.EventStepDiscard:
			fmt.Fprintf(out, "… discarded partial reply, retrying: %s\n", ev.Text)
		case agent.EventNotice:
			if interactiveNotices {
				label := "warning"
				if ev.NoticeLevel == "info" {
					label = "notice"
				}
				fmt.Fprintf(out, "%s: %s\n", label, ev.Text)
			}
		case agent.EventToolBackgrounded:
			fmt.Fprintf(out, "… bash running in background (%s)\n", ev.JobID)
		case agent.EventBackgroundWait:
			fmt.Fprintf(out, "waiting for background jobs: %s\n", ev.Text)
		case agent.EventSubtaskStarted:
			if ev.Background {
				fmt.Fprintf(out, "background investigation %s started\n", ev.InvocationID)
			}
		case agent.EventSubtaskDone:
			fmt.Fprintf(out, "background investigation %s %s\n", ev.InvocationID, ev.Text)
		case agent.EventToolBackgroundDone:
			if ev.ToolErr != nil {
				fmt.Fprintf(out, "background job %s finished with error: %v\n", ev.JobID, ev.ToolErr)
			} else {
				fmt.Fprintf(out, "background job %s finished\n", ev.JobID)
			}
		}
	}
}

// askFromScanner is the plain CLI's approval prompt: it reads the
// answer from the same scanner the REPL loop uses, so an answer
// piped after a task ("y" on the next line) is read from the
// already-buffered stream instead of a fresh reader that would see
// EOF. Interactive TTY input behaves the same either way — the
// terminal only delivers a line once it is typed — and type-ahead
// ("y" typed before the prompt appears) now works too, instead of
// being swallowed by the scanner's read-ahead.
func askFromScanner(scanner *input.Lines) func(agent.ApprovalRequest) (bool, error) {
	return func(req agent.ApprovalRequest) (bool, error) {
		release, err := scanner.BeginPrompt(req.Context)
		if err != nil {
			return false, err
		}
		defer release()
		fmt.Printf("%s [y/N] ", req.Prompt())
		line, err := scanner.Read(req.Context)
		if err != nil {
			return false, err
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		return ans == "y" || ans == "yes", nil
	}
}

// confirmContinuationFromScanner is the plain CLI's doom-loop
// prompt. It shares the REPL scanner with askFromScanner, for the
// same buffered-stdin reason.
func confirmContinuationFromScanner(scanner *input.Lines) func(agent.ContinuationRequest) (agent.ContinuationDecision, error) {
	return func(req agent.ContinuationRequest) (agent.ContinuationDecision, error) {
		release, err := scanner.BeginPrompt(req.Context)
		if err != nil {
			return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, err
		}
		defer release()
		fmt.Printf("Repeated tool call: %s %s was requested %d times with identical input. Continue once (o), always this session (s), or stop (d)? [o/s/d] ", req.ToolName, req.InputPreview, req.RepeatCount)
		line, err := scanner.Read(req.Context)
		if err != nil {
			return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, err
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "o", "once", "y", "yes":
			return agent.ContinuationDecision{Outcome: agent.ContinuationOnce}, nil
		case "s", "session", "always":
			return agent.ContinuationDecision{Outcome: agent.ContinuationSession}, nil
		default:
			return agent.ContinuationDecision{Outcome: agent.ContinuationDeny}, nil
		}
	}
}

// askQuestionFromScanner is the plain CLI's ask_user prompt.
func askQuestionFromScanner(scanner *input.Lines) func(agent.QuestionRequest) (agent.QuestionAnswers, error) {
	return func(req agent.QuestionRequest) (agent.QuestionAnswers, error) {
		release, err := scanner.BeginPrompt(req.Context)
		if err != nil {
			return agent.QuestionAnswers{}, err
		}
		defer release()
		var answers []agent.QuestionAnswer
		for i, q := range req.Questions {
			if q.Header != "" {
				fmt.Printf("%s\n", q.Header)
			}
			fmt.Printf("Q%d: %s\n", i+1, q.Question)
			for j, o := range q.Options {
				if o.Description != "" {
					fmt.Printf("  %d. %s — %s\n", j+1, o.Label, o.Description)
				} else {
					fmt.Printf("  %d. %s\n", j+1, o.Label)
				}
			}
			fmt.Printf("  (pick %s, or type your own answer) > ", map[bool]string{true: "numbers, comma-separated", false: "a number"}[q.MultiSelect])
			line, err := scanner.Read(req.Context)
			if err != nil {
				return agent.QuestionAnswers{}, err
			}
			line = strings.TrimSpace(line)
			ans := agent.QuestionAnswer{Question: i}
			// Numbers select options; anything else is free text.
			parts := strings.Split(line, ",")
			allNumbers := len(parts) > 0
			var picked []string
			for _, p := range parts {
				p = strings.TrimSpace(p)
				n, err := strconv.Atoi(p)
				if err != nil || n < 1 || n > len(q.Options) {
					allNumbers = false
					break
				}
				picked = append(picked, q.Options[n-1].Label)
			}
			if allNumbers {
				if !q.MultiSelect && len(picked) > 1 {
					picked = picked[:1]
				}
				ans.Selected = picked
			} else {
				ans.Custom = line
			}
			answers = append(answers, ans)
		}
		return agent.QuestionAnswers{Answers: answers}, nil
	}
}

func startupBanner(a *app.App) string {
	stepsLimit, stepsLimited := a.EffectiveMaxSteps()
	return fmt.Sprintf("velorax %s  api=%s  model=%s  root=%s  mode=%s  max-steps=%s  session=%s",
		version, a.Cfg.Client.API, a.Cfg.Client.Model, a.Root, a.Cfg.Mode, app.FormatMaxSteps(stepsLimit, stepsLimited), a.Store.ID)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "velorax:", err)
	os.Exit(1)
}

type printJSONResult struct {
	Session        string    `json:"session"`
	Model          string    `json:"model"`
	API            string    `json:"api"`
	Text           string    `json:"text"`
	TerminalReason string    `json:"terminal_reason,omitempty"`
	TaskOutcome    string    `json:"task_outcome,omitempty"`
	Usage          llm.Usage `json:"usage"`
	Error          string    `json:"error,omitempty"`
}

func resolvePrintPrompt(flagVal string, stdin *os.File) (string, error) {
	readPiped := func() (string, error) {
		if stdin == nil {
			return "", nil
		}
		info, err := stdin.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return "", nil
		}
		data, err := io.ReadAll(io.LimitReader(stdin, maxPipedStdinBytes+1))
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		if len(data) > maxPipedStdinBytes {
			return "", fmt.Errorf("stdin exceeds %d-byte limit", maxPipedStdinBytes)
		}
		return strings.TrimSpace(string(data)), nil
	}
	if strings.TrimSpace(flagVal) == "-" {
		piped, err := readPiped()
		if err != nil {
			return "", err
		}
		if piped == "" {
			return "", fmt.Errorf("-p - requires non-empty input on stdin")
		}
		return piped, nil
	}
	piped, err := readPiped()
	if err != nil {
		return "", err
	}
	if piped == "" {
		return flagVal, nil
	}
	return flagVal + "\n\n[stdin]\n" + piped, nil
}

// viewSession has no writable Store, provider configuration or tool executor.
func viewSession(w io.Writer, id string) error {
	msgs, err := session.Load(id)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	for _, m := range msgs {
		if err := enc.Encode(m); err != nil {
			return err
		}
	}
	return nil
}
