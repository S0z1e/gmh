// Package hooks executes lightweight declarative shell hooks configured in
// config.json (PreToolUse, PostToolUse, Stop, SessionStart). Hooks coexist with
// JS plugins and provide a zero-code way to run formatters, linters, guards, or
// notifications on lifecycle events.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	EventPreToolUse   = "PreToolUse"
	EventPostToolUse  = "PostToolUse"
	EventStop         = "Stop"
	EventSessionStart = "SessionStart"

	defaultTimeout     = 10 * time.Second
	maxHookOutputBytes = 64 * 1024
)

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	if rem := l.max - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = l.buf.Write(p)
	}
	return orig, nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

// Rule defines one shell hook entry in config.json.
type Rule struct {
	// Matcher is an optional regex matched against the tool name (for
	// PreToolUse / PostToolUse). Empty matches all tools.
	Matcher string `json:"matcher,omitempty"`
	// Command is executed via sh -c (or cmd /c on Windows).
	Command string `json:"command"`
	// TimeoutSeconds overrides the default 10s hook timeout.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// Config maps lifecycle event names (PreToolUse, PostToolUse, Stop, SessionStart)
// to ordered lists of shell hook rules.
type Config map[string][]Rule

// Payload is serialized as JSON to the hook command's stdin.
type Payload struct {
	Event     string          `json:"event"`
	SessionID string          `json:"session_id,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
	Output    string          `json:"output,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Workspace string          `json:"workspace,omitempty"`
}

// Runner executes configured shell hooks in a workspace directory.
type Runner struct {
	Workspace string
	rules     map[string][]compiledRule
}

type compiledRule struct {
	matcher *regexp.Regexp
	command string
	timeout time.Duration
}

// NewRunner compiles a Config into a Runner. Invalid regexes return an error.
func NewRunner(workspace string, cfg Config) (*Runner, error) {
	if len(cfg) == 0 {
		return nil, nil
	}
	r := &Runner{
		Workspace: workspace,
		rules:     make(map[string][]compiledRule, len(cfg)),
	}
	for event, list := range cfg {
		switch event {
		case EventPreToolUse, EventPostToolUse, EventStop, EventSessionStart:
		default:
			return nil, fmt.Errorf("hooks: unknown event %q (supported: PreToolUse, PostToolUse, Stop, SessionStart)", event)
		}
		for _, rule := range list {
			if rule.TimeoutSeconds < 0 {
				return nil, fmt.Errorf("hooks.%s timeoutSeconds must be >= 0", event)
			}
			cmd := strings.TrimSpace(rule.Command)
			if cmd == "" {
				continue
			}
			var re *regexp.Regexp
			if rule.Matcher != "" {
				var err error
				re, err = regexp.Compile(rule.Matcher)
				if err != nil {
					return nil, fmt.Errorf("hooks.%s matcher %q: %w", event, rule.Matcher, err)
				}
			}
			to := defaultTimeout
			if rule.TimeoutSeconds > 0 {
				to = time.Duration(rule.TimeoutSeconds) * time.Second
			}
			r.rules[event] = append(r.rules[event], compiledRule{
				matcher: re,
				command: cmd,
				timeout: to,
			})
		}
	}
	if len(r.rules) == 0 {
		return nil, nil
	}
	return r, nil
}

// Run executes all matching rules for p.Event in order.
// For blocking events (PreToolUse, Stop), a non-zero exit code stops execution
// immediately and returns the blocking error. For notification events
// (PostToolUse, SessionStart), all matching rules run and any errors are joined.
func (r *Runner) Run(ctx context.Context, p Payload) (string, error) {
	if r == nil {
		return "", nil
	}
	list := r.rules[p.Event]
	if len(list) == 0 {
		return "", nil
	}
	if p.Workspace == "" {
		p.Workspace = r.Workspace
	}
	failFast := p.Event == EventPreToolUse || p.Event == EventStop
	var input []byte
	var outputs []string
	var errs []error
	for _, rule := range list {
		if rule.matcher != nil && !rule.matcher.MatchString(p.Tool) {
			continue
		}
		if input == nil {
			if len(p.Args) > 0 && !json.Valid(p.Args) {
				p.Args = nil
			}
			var err error
			input, err = json.Marshal(p)
			if err != nil {
				return "", err
			}
		}
		hctx, cancel := context.WithTimeout(ctx, rule.timeout)
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(hctx, "cmd", "/c", rule.command)
		} else {
			cmd = exec.CommandContext(hctx, "sh", "-c", rule.command)
		}
		configureHookCmd(cmd)
		if r.Workspace != "" {
			cmd.Dir = r.Workspace
		}
		cmd.Stdin = bytes.NewReader(input)
		stdout := limitedBuffer{max: maxHookOutputBytes}
		stderr := limitedBuffer{max: maxHookOutputBytes}
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(stdout.String())
			}
			if msg == "" {
				msg = runErr.Error()
			}
			hookErr := fmt.Errorf("hook %s blocked/failed: %s", p.Event, msg)
			if failFast {
				return strings.Join(outputs, "\n"), hookErr
			}
			errs = append(errs, hookErr)
			continue
		}
		if out := strings.TrimSpace(stdout.String()); out != "" {
			outputs = append(outputs, out)
		}
	}
	return strings.Join(outputs, "\n"), errors.Join(errs...)
}
