package tools

import (
	"context"
	"strings"
	"testing"
)

func TestTodoWriteTool(t *testing.T) {
	e := &Executor{Root: t.TempDir()}
	res, err := e.Dispatch(context.Background(), TodoWriteTool, `{"todos":[{"id":"1","content":"Inspect codebase","status":"completed"},{"id":"2","content":"Implement fix","status":"in_progress"},{"id":"3","content":"Run tests","status":"pending"}]}`)
	if err != nil {
		t.Fatalf("todo_write failed: %v", err)
	}
	if !strings.Contains(res.Text, "[x] (1) Inspect codebase") || !strings.Contains(res.Text, "[~] (2) Implement fix") {
		t.Fatalf("unexpected output: %q", res.Text)
	}
	if got := e.Todos.List(); len(got) != 3 {
		t.Fatalf("len(Todos) = %d, want 3", len(got))
	}

	// Duplicate ID rejected.
	if _, err := e.TodoWrite(TodoWriteArgs{Todos: []TodoItem{
		{ID: "1", Content: "a", Status: "pending"},
		{ID: "1", Content: "b", Status: "pending"},
	}}); err == nil {
		t.Fatal("expected duplicate id error")
	}

	// Invalid status rejected.
	if _, err := e.TodoWrite(TodoWriteArgs{Todos: []TodoItem{
		{ID: "1", Content: "a", Status: "done"},
	}}); err == nil {
		t.Fatal("expected invalid status error")
	}
}
