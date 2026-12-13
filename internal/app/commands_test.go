package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"velorax/internal/agent"
	"velorax/internal/llm"
	"velorax/internal/session"
	"velorax/internal/tools"
)

func TestREPLHelpStatusAndExport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	root := t.TempDir()
	store, err := session.Open("cmd-test", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	exec := &tools.Executor{Root: root, Undo: &tools.UndoStack{}}
	_, _ = exec.TodoWrite(tools.TodoWriteArgs{Todos: []tools.TodoItem{{ID: "1", Content: "ship feature", Status: "in_progress"}}})

	a := &App{
		Root:             root,
		Store:            store,
		WorkspaceTrusted: true,
		ContextLimit:     128000,
		Undo:             exec.Undo,
		History: []llm.Message{
			{Role: "user", Content: "hello world"},
			{Role: "assistant", Content: "hi there", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.FunctionCall{Name: "read", Arguments: "{}"}}}},
			{Role: "tool", ToolCallID: "c1", Content: "file contents"},
		},
		Cfg: &agent.Config{
			Client: &llm.Client{Model: "gemini-2.5-pro", API: "gemini"},
			Exec:   exec,
			Mode:   "ask-for-approval",
		},
	}

	var out []string
	runner := &Runner{
		App: a,
		Print: func(format string, args ...any) {
			out = append(out, fmt.Sprintf(format, args...))
		},
	}

	// /help
	if quit := runner.Handle(context.Background(), "/help"); quit {
		t.Fatal("/help should not quit")
	}
	if len(out) == 0 || !strings.Contains(out[len(out)-1], "/export") || !strings.Contains(out[len(out)-1], "/status") {
		t.Fatalf("unexpected /help output: %v", out)
	}

	// /status
	if quit := runner.Handle(context.Background(), "/status"); quit {
		t.Fatal("/status should not quit")
	}
	statusOut := out[len(out)-1]
	for _, want := range []string{"cmd-test", "gemini-2.5-pro", "api=gemini", "todos=1", "trusted"} {
		if !strings.Contains(statusOut, want) {
			t.Fatalf("/status missing %q:\n%s", want, statusOut)
		}
	}

	// /export default filename
	if quit := runner.Handle(context.Background(), "/export"); quit {
		t.Fatal("/export should not quit")
	}
	defaultExport := filepath.Join(root, "session-cmd-test.md")
	data, err := os.ReadFile(defaultExport)
	if err != nil {
		t.Fatalf("read exported file: %v", err)
	}
	md := string(data)
	for _, want := range []string{"# Session cmd-test", "hello world", "hi there", "`read`", "file contents"} {
		if !strings.Contains(md, want) {
			t.Fatalf("exported markdown missing %q:\n%s", want, md)
		}
	}

	// /export custom nested path
	if _, err := runner.ExportMarkdown("docs/review.md"); err != nil {
		t.Fatalf("nested export failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "docs", "review.md")); err != nil {
		t.Fatalf("expected nested export file: %v", err)
	}

	// /export traversal outside workspace must be rejected
	if _, err := runner.ExportMarkdown("../escape.md"); err == nil {
		t.Fatal("expected workspace jail error for ../escape.md")
	}
}
