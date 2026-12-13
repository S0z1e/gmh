package tools

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func TestUndoStackBoundsAndSymlinkSafety(t *testing.T) {
	t.Run("oversized_file_skipped", func(t *testing.T) {
		dir := t.TempDir()
		big := filepath.Join(dir, "big.bin")
		if err := os.WriteFile(big, bytes.Repeat([]byte("A"), maxUndoFileBytes+1), 0644); err != nil {
			t.Fatal(err)
		}
		u := &UndoStack{}
		u.BeginTurn()
		u.RecordBeforeModify(big)
		if u.Len() != 0 {
			t.Fatalf("expected oversized file to be skipped, got Len()=%d", u.Len())
		}
	})

	t.Run("total_bytes_evicts_oldest_turns", func(t *testing.T) {
		dir := t.TempDir()
		u := &UndoStack{}
		// Each file is 6 MiB (< 8 MiB per-file cap); 14 turns = 84 MiB (> 64 MiB total cap).
		payload := bytes.Repeat([]byte("B"), 6<<20)
		p := filepath.Join(dir, "blob.bin")
		if err := os.WriteFile(p, payload, 0644); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 14; i++ {
			u.BeginTurn()
			u.RecordBeforeModify(p)
		}
		if u.totalBytes > maxUndoTotalBytes {
			t.Fatalf("totalBytes = %d exceeded cap %d", u.totalBytes, maxUndoTotalBytes)
		}
		if u.Len() >= 14 {
			t.Fatalf("expected oldest turns to be evicted, got Len()=%d", u.Len())
		}
	})

	t.Run("refuses_symlink_on_record_and_restore", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires Unix")
		}
		dir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(outside, []byte("keep-me"), 0644); err != nil {
			t.Fatal(err)
		}
		// Symlink already present before RecordBeforeModify must not be recorded.
		link := filepath.Join(dir, "prelink.txt")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		u := &UndoStack{}
		u.BeginTurn()
		u.RecordBeforeModify(link)
		if u.Len() != 0 {
			t.Fatalf("symlink should not be recorded, got Len()=%d", u.Len())
		}

		// Regular file replaced by a symlink before UndoLastTurn must be refused.
		reg := filepath.Join(dir, "reg.txt")
		if err := os.WriteFile(reg, []byte("orig"), 0644); err != nil {
			t.Fatal(err)
		}
		u.BeginTurn()
		u.RecordBeforeModify(reg)
		if err := os.Remove(reg); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, reg); err != nil {
			t.Fatal(err)
		}
		if _, err := u.UndoLastTurn(); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink refusal error, got %v", err)
		}
		got, err := os.ReadFile(outside)
		if err != nil || string(got) != "keep-me" {
			t.Fatalf("outside file was modified through symlink: %q, %v", got, err)
		}
	})
}
