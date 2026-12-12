package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUndoStack(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "a.txt")
	created := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(existing, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}

	u := &UndoStack{}
	u.BeginTurn()
	u.RecordBeforeModify(existing)
	if err := os.WriteFile(existing, []byte("modified-1"), 0644); err != nil {
		t.Fatal(err)
	}
	// Second edit in same turn must not overwrite the original snapshot.
	u.RecordBeforeModify(existing)
	if err := os.WriteFile(existing, []byte("modified-2"), 0644); err != nil {
		t.Fatal(err)
	}
	u.RecordBeforeModify(created)
	if err := os.WriteFile(created, []byte("new-file"), 0644); err != nil {
		t.Fatal(err)
	}

	paths, err := u.UndoLastTurn()
	if err != nil {
		t.Fatalf("UndoLastTurn: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("restored %d paths, want 2", len(paths))
	}
	got, err := os.ReadFile(existing)
	if err != nil || string(got) != "original" {
		t.Fatalf("existing = %q, %v", got, err)
	}
	if _, err := os.Stat(created); !os.IsNotExist(err) {
		t.Fatalf("created file still exists: %v", err)
	}
	if _, err := u.UndoLastTurn(); err == nil {
		t.Fatal("expected nothing-to-undo error")
	}
}
