// Package hooks executes lightweight declarative shell hooks configured in
// config.json (PreToolUse, PostToolUse, Stop, SessionStart). Hooks coexist with
// JS plugins and provide a zero-code way to run formatters, linters, guards, or
// notifications on lifecycle events.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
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

	defaultTimeout = 10 * time.Second
)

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
		for _, rule := range list {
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
// For PreToolUse, a non-zero exit code stops execution and returns a blocking
// error containing the hook's stderr/stdout message.
// For other events, non-zero exit codes are returned as non-fatal notices.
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
	input, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	var outputs []string
	for _, rule := range list {
		if rule.matcher != nil && !rule.matcher.MatchString(p.Tool) {
			continue
		}
		hctx, cancel := context.WithTimeout(ctx, rule.timeout)
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(hctx, "cmd", "/c", rule.command)
		} else {
			cmd = exec.CommandContext(hctx, "sh", "-c", rule.command)
		}
		if r.Workspace != "" {
			cmd.Dir = r.Workspace
		}
		cmd.Stdin = bytes.NewReader(input)
		var stdout, stderr bytes.Buffer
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
			return strings.Join(outputs, "\n"), fmt.Errorf("hook %s blocked/failed: %s", p.Event, msg)
		}
		if out := strings.TrimSpace(stdout.String()); out != "" {
			outputs = append(outputs, out)
		}
	}
	return strings.Join(outputs, "\n"), nil
}
