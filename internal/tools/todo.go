package tools

import (
	"fmt"
	"strings"
	"sync"
)

const TodoWriteTool = "todo_write"

// TodoItem represents one step in the agent's session task list.
type TodoItem struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status"`
}

// TodoWriteArgs replaces the session's task list with the supplied items.
type TodoWriteArgs struct {
	Todos []TodoItem `json:"todos"`
}

// TodoStore holds the current session's structured task list.
type TodoStore struct {
	mu    sync.Mutex
	items []TodoItem
}

// Replace validates and replaces the stored task list, returning a formatted summary.
func (s *TodoStore) Replace(items []TodoItem) (string, error) {
	seen := make(map[string]struct{}, len(items))
	cleaned := make([]TodoItem, 0, len(items))
	for i, it := range items {
		id := strings.TrimSpace(it.ID)
		if id == "" {
			id = fmt.Sprintf("%d", i+1)
		}
		if _, dup := seen[id]; dup {
			return "", fmt.Errorf("duplicate todo id %q", id)
		}
		seen[id] = struct{}{}
		content := strings.TrimSpace(it.Content)
		if content == "" {
			return "", fmt.Errorf("todo %q has empty content", id)
		}
		switch it.Status {
		case "pending", "in_progress", "completed", "cancelled":
		default:
			return "", fmt.Errorf("todo %q has invalid status %q (must be pending, in_progress, completed, or cancelled)", id, it.Status)
		}
		cleaned = append(cleaned, TodoItem{ID: id, Content: content, Status: it.Status})
	}
	s.mu.Lock()
	s.items = cleaned
	s.mu.Unlock()
	return formatTodoList(cleaned), nil
}

// List returns a copy of the current task list.
func (s *TodoStore) List() []TodoItem {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TodoItem, len(s.items))
	copy(out, s.items)
	return out
}

// Clear drops all stored todos for the current session.
func (s *TodoStore) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.items = nil
	s.mu.Unlock()
}

// Format returns a human-readable checklist of the current session's todos.
func (s *TodoStore) Format() string {
	items := s.List()
	if len(items) == 0 {
		return "No todos in this session."
	}
	return formatTodoList(items)
}

func formatTodoList(items []TodoItem) string {
	if len(items) == 0 {
		return "Todo list cleared (0 items)."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Updated todo list (%d items):\n", len(items))
	for _, it := range items {
		var mark string
		switch it.Status {
		case "completed":
			mark = "[x]"
		case "in_progress":
			mark = "[~]"
		case "cancelled":
			mark = "[-]"
		default:
			mark = "[ ]"
		}
		fmt.Fprintf(&b, "- %s (%s) %s\n", mark, it.ID, it.Content)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (e *Executor) todoStore() *TodoStore {
	e.auditMu.Lock()
	defer e.auditMu.Unlock()
	if e.Todos == nil {
		e.Todos = &TodoStore{}
	}
	return e.Todos
}

func (e *Executor) TodoWrite(a TodoWriteArgs) (string, error) {
	return e.todoStore().Replace(a.Todos)
}

// ListTodos safely returns the current session's todos without racing lazy init.
func (e *Executor) ListTodos() []TodoItem {
	if e == nil {
		return nil
	}
	e.auditMu.Lock()
	todos := e.Todos
	e.auditMu.Unlock()
	return todos.List()
}

// FormatTodos safely returns the formatted checklist for the current session.
func (e *Executor) FormatTodos() string {
	if e == nil {
		return "No todos in this session."
	}
	e.auditMu.Lock()
	todos := e.Todos
	e.auditMu.Unlock()
	return todos.Format()
}

// ClearTodos safely clears the current session's todos.
func (e *Executor) ClearTodos() {
	if e == nil {
		return
	}
	e.auditMu.Lock()
	todos := e.Todos
	e.auditMu.Unlock()
	todos.Clear()
}
