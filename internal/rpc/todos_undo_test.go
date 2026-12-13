package rpc

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRPCTodosAndUndoSessionIsolation(t *testing.T) {
	steps := []fakeStep{
		{
			kind: "tool",
			tool: "todo_write",
			args: map[string]any{
				"todos": []map[string]any{
					{"id": "1", "content": "write file", "status": "in_progress"},
				},
			},
		},
		{
			kind: "tool",
			tool: "write",
			args: map[string]any{
				"path":    "note.txt",
				"content": "hello undo",
			},
		},
		{
			kind: "text",
			text: "done",
		},
	}
	a, runner, _ := setupTestApp(t, "auto", steps)
	d := startDriver(t, a, runner)
	d.waitFor("ready", 5*time.Second)

	// Empty initially.
	res := d.query(t, "t0", "todos", nil)
	if items, ok := res["todos"].([]any); !ok || len(items) != 0 {
		t.Fatalf("initial todos = %#v, want []", res["todos"])
	}

	// Run turn that writes a todo and creates note.txt.
	d.send(map[string]any{"id": "p1", "type": "prompt", "message": "create note"})
	d.waitFor("response", 5*time.Second)
	if settled := d.waitFor("agent_settled", 10*time.Second); settled["error"] != nil {
		t.Fatalf("turn error: %v", settled["error"])
	}

	res = d.query(t, "t1", "todos", nil)
	items, ok := res["todos"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("todos after turn = %#v, want 1 item", res["todos"])
	}
	state := d.query(t, "s1", "get_state", nil)
	if got, _ := state["undo_turns"].(float64); got != 1 {
		t.Fatalf("undo_turns = %v, want 1", state["undo_turns"])
	}

	// Slash /todo routes to read-only todos query.
	slash := d.query(t, "t2", "prompt", map[string]any{"message": "/todo"})
	if slashItems, ok := slash["todos"].([]any); !ok || len(slashItems) != 1 {
		t.Fatalf("/todo response = %#v, want 1 item", slash)
	}

	// Undo removes note.txt.
	notePath := filepath.Join(a.Root, "note.txt")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("expected note.txt before undo: %v", err)
	}
	undoRes := d.query(t, "u1", "undo", nil)
	if restored, ok := undoRes["restored"].([]any); !ok || len(restored) != 1 {
		t.Fatalf("undo response = %#v, want 1 restored path", undoRes)
	}
	if _, err := os.Stat(notePath); !os.IsNotExist(err) {
		t.Fatalf("expected note.txt removed after undo, err=%v", err)
	}

	// Switching to a new session clears todos and undo state.
	_ = d.query(t, "n1", "new_session", nil)
	res = d.query(t, "t3", "todos", nil)
	if items, ok := res["todos"].([]any); !ok || len(items) != 0 {
		t.Fatalf("todos after new_session = %#v, want []", res["todos"])
	}
	state = d.query(t, "s2", "get_state", nil)
	if got, _ := state["undo_turns"].(float64); got != 0 {
		t.Fatalf("undo_turns after new_session = %v, want 0", state["undo_turns"])
	}

	// search_sessions finds the earlier session by prompt text.
	search := d.query(t, "sr1", "search_sessions", map[string]any{"query": "create note"})
	if matches, ok := search["matches"].([]any); !ok || len(matches) != 1 {
		t.Fatalf("search_sessions = %#v, want 1 match", search)
	}
}
