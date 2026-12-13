package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"velorax/internal/fileguard"
	"velorax/internal/session"
)

func (r *Runner) printHelp() {
	var b strings.Builder
	b.WriteString("Built-in commands:\n")
	b.WriteString("  /help                  Show this help message\n")
	b.WriteString("  /status                Show session, model, trust, sandbox, undo, and todo status\n")
	b.WriteString("  /model [prov/model]    List models or switch the active model\n")
	b.WriteString("  /permissions [mode]    Show or change approval mode\n")
	b.WriteString("  /attach [path]         Attach a UTF-8 text file (or list pending attachments)\n")
	b.WriteString("  /image <path>          Attach an image to the next turn\n")
	b.WriteString("  /sessions [search <q>] List saved sessions or search transcripts by keyword\n")
	b.WriteString("  /resume <id>           Switch to an existing session\n")
	b.WriteString("  /rename <old> <new>    Rename a session\n")
	b.WriteString("  /skill:<name>          Load a discovered skill into the session\n")
	b.WriteString("  /plugins               List loaded JS plugins\n")
	b.WriteString("  /todo                  Show the current session's task checklist\n")
	b.WriteString("  /jobs [stop <id>]      List or stop background bash jobs\n")
	b.WriteString("  /usage                 Show session and current-run token totals\n")
	b.WriteString("  /undo                  Revert file edits made during the last turn\n")
	b.WriteString("  /rollback [N]          Drop the last N turns (default 1) with backup\n")
	b.WriteString("  /export [path]         Export current session transcript to Markdown\n")
	b.WriteString("  /compact               Summarize conversation context into a checkpoint\n")
	b.WriteString("  /clear                 Drop conversation context from the prompt\n")
	b.WriteString("  /prune-artifacts       Remove unreferenced image blobs older than 7 days\n")
	b.WriteString("  /quit, /exit           Close session jobs and exit")

	if r.App.Plugins != nil {
		if names := r.App.Plugins.CommandNames(); len(names) > 0 {
			b.WriteString("\n\nPlugin commands:\n")
			for i, name := range names {
				if i > 0 {
					b.WriteByte('\n')
				}
				fmt.Fprintf(&b, "  /%s", name)
			}
		}
	}
	r.Print("%s", b.String())
}

func (r *Runner) printStatus() {
	a := r.App
	sessionID := ""
	if a.Store != nil {
		sessionID = a.Store.ID
	}
	model, api, mode := "", "", ""
	sandbox := false
	mcpTools := 0
	todoCount := 0
	if a.Cfg != nil {
		if a.Cfg.Client != nil {
			model = a.Cfg.Client.Model
			api = a.Cfg.Client.API
		}
		mode = a.Cfg.ApprovalMode()
		if a.Cfg.Exec != nil {
			sandbox = a.Cfg.Exec.Sandbox
			todoCount = len(a.Cfg.Exec.ListTodos())
		}
	}
	if a.MCP != nil {
		mcpTools = len(a.MCP.ToolDefs())
	}
	undoTurns := 0
	if a.Undo != nil {
		undoTurns = a.Undo.Len()
	}
	trust := "untrusted"
	if a.WorkspaceTrusted {
		trust = "trusted"
	}
	stepsLimit, stepsLimited := a.EffectiveMaxSteps()
	var b strings.Builder
	fmt.Fprintf(&b, "Session:     %s (%d messages)\n", sessionID, len(a.History))
	fmt.Fprintf(&b, "Workspace:   %s (%s)\n", a.Root, trust)
	fmt.Fprintf(&b, "Model:       %s (api=%s, context=%d, max-steps=%s)\n", model, api, a.ContextLimit, FormatMaxSteps(stepsLimit, stepsLimited))
	fmt.Fprintf(&b, "Safety:      mode=%s  tool-mode=%s  sandbox=%t\n", mode, a.ToolMode(), sandbox)
	fmt.Fprintf(&b, "State:       todos=%d  undo-turns=%d  mcp-tools=%d", todoCount, undoTurns, mcpTools)
	r.Print("%s", b.String())
}

// ExportMarkdown writes the current session transcript to a Markdown file
// inside the workspace root (jailed via fileguard). When relPath is empty,
// it defaults to session-<id>.md in the workspace root.
func (r *Runner) ExportMarkdown(relPath string) (string, error) {
	if r.App == nil || r.App.Root == "" {
		return "", fmt.Errorf("no workspace configured")
	}
	sessionID := "transcript"
	if r.App.Store != nil && r.App.Store.ID != "" {
		sessionID = r.App.Store.ID
	}
	if strings.TrimSpace(relPath) == "" {
		relPath = fmt.Sprintf("session-%s.md", sessionID)
	}
	target, err := fileguard.Prepare(r.App.Root, relPath)
	if err != nil {
		return "", fmt.Errorf("export path %q: %w", relPath, err)
	}
	defer target.Close()
	if err := target.CreateParents(); err != nil {
		return "", fmt.Errorf("export create parents: %w", err)
	}
	if err := target.Check(); err != nil {
		return "", fmt.Errorf("export path %q: %w", relPath, err)
	}
	md := session.FormatMarkdown(sessionID, r.App.History)
	f, err := target.Parent.OpenFile(target.Name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return "", fmt.Errorf("export write %q: %w", relPath, err)
	}
	_, werr := f.WriteString(md)
	cerr := f.Close()
	if werr != nil {
		return "", fmt.Errorf("export write %q: %w", relPath, werr)
	}
	if cerr != nil {
		return "", fmt.Errorf("export close %q: %w", relPath, cerr)
	}
	return filepath.Join(r.App.Root, target.Path), nil
}

func (r *Runner) printSessionSearch(query string) {
	if query == "" {
		r.Print("Usage: /sessions search <query>")
		return
	}
	matches, err := session.Search(query, 20)
	if err != nil {
		r.Print("[error] %v", err)
		return
	}
	if len(matches) == 0 {
		r.Print("No sessions matching %q.", query)
		return
	}
	r.Print("Sessions matching %q (%d):", query, len(matches))
	for _, m := range matches {
		r.Print("  %s (%s, %d msgs) — %s", m.SessionID, m.Role, m.Messages, m.Snippet)
	}
}
