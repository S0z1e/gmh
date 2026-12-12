package tools

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// snapshotWorkspace captures every regular file under root as relPath -> bytes.
func snapshotWorkspace(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		t.Fatalf("walk workspace: %v", err)
	}
	return out
}

func assertWorkspaceEqual(t *testing.T, step string, want, got map[string][]byte) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: file count mismatch: want %d (%v), got %d (%v)", step, len(want), sortedKeys(want), len(got), sortedKeys(got))
	}
	for k, wv := range want {
		gv, ok := got[k]
		if !ok {
			t.Fatalf("%s: missing file %q", step, k)
		}
		if !bytes.Equal(wv, gv) {
			t.Fatalf("%s: content mismatch for %q:\nwant: %q\ngot:  %q", step, k, string(wv), string(gv))
		}
	}
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestPropertyUndoStackRoundTrip verifies the core Undo invariant:
// Any random sequence of up to maxUndoTurns turns containing multiple writes,
// edits, and creations per turn must be 100% reversible byte-for-byte when
// undone in LIFO order.
func TestPropertyUndoStackRoundTrip(t *testing.T) {
	const trials = 40
	rng := rand.New(rand.NewSource(42))

	for trial := 0; trial < trials; trial++ {
		dir := t.TempDir()
		undo := &UndoStack{}
		exec := &Executor{Root: dir, Undo: undo}

		// Seed 1..4 initial files.
		filePool := []string{"a.txt", "b.txt", "sub/c.txt", "sub/d.txt", "e.txt"}
		initialCount := 1 + rng.Intn(3)
		for i := 0; i < initialCount; i++ {
			p := filepath.Join(dir, filePool[i])
			if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				t.Fatal(err)
			}
			content := fmt.Sprintf("init-%d-%d\nline2\n", trial, i)
			if err := os.WriteFile(p, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}

		// Record ground-truth workspace state before each turn.
		var history []map[string][]byte
		turns := 1 + rng.Intn(maxUndoTurns)

		for turn := 0; turn < turns; turn++ {
			before := snapshotWorkspace(t, dir)
			undo.BeginTurn()

			ops := 1 + rng.Intn(5)
			didModify := false
			for op := 0; op < ops; op++ {
				target := filePool[rng.Intn(len(filePool))]
				switch rng.Intn(3) {
				case 0, 1: // write (create or overwrite)
					body := fmt.Sprintf("t%d-turn%d-op%d-val%d\n", trial, turn, op, rng.Intn(1000))
					if _, err := exec.Write(WriteArgs{Path: target, Content: body, Overwrite: true}); err != nil {
						t.Fatalf("trial %d turn %d write %s: %v", trial, turn, target, err)
					}
					didModify = true
				case 2: // edit existing file if present
					abs := filepath.Join(dir, target)
					raw, err := os.ReadFile(abs)
					if err != nil || len(raw) == 0 {
						continue
					}
					lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
					if len(lines) == 0 || lines[0] == "" {
						continue
					}
					replacement := fmt.Sprintf("edited-%d-%d-%d", trial, turn, op)
					if _, err := exec.Edit(EditArgs{Path: target, OldText: lines[0], NewText: replacement}); err == nil {
						didModify = true
					}
				}
			}
			if didModify {
				history = append(history, before)
			}
		}

		// Undo every recorded turn in LIFO order and verify exact byte-for-byte state.
		for i := len(history) - 1; i >= 0; i-- {
			if _, err := undo.UndoLastTurn(); err != nil {
				t.Fatalf("trial %d undo step %d: %v", trial, i, err)
			}
			got := snapshotWorkspace(t, dir)
			assertWorkspaceEqual(t, fmt.Sprintf("trial %d undo->turn %d", trial, i), history[i], got)
		}

		// One extra undo must fail with "nothing to undo".
		if _, err := undo.UndoLastTurn(); err == nil {
			t.Fatalf("trial %d: expected error when undo stack is empty", trial)
		}
	}
}

// TestPropertyUndoStackBoundedHistory verifies that UndoStack never retains
// more than maxUndoTurns turns regardless of how many turns occur.
func TestPropertyUndoStackBoundedHistory(t *testing.T) {
	dir := t.TempDir()
	undo := &UndoStack{}
	exec := &Executor{Root: dir, Undo: undo}

	totalTurns := maxUndoTurns + 15
	for i := 0; i < totalTurns; i++ {
		undo.BeginTurn()
		if _, err := exec.Write(WriteArgs{
			Path:      "counter.txt",
			Content:   fmt.Sprintf("turn-%d\n", i),
			Overwrite: true,
		}); err != nil {
			t.Fatalf("write turn %d: %v", i, err)
		}
	}

	undone := 0
	for {
		if _, err := undo.UndoLastTurn(); err != nil {
			break
		}
		undone++
		if undone > maxUndoTurns+1 {
			t.Fatalf("undo exceeded maxUndoTurns (%d)", maxUndoTurns)
		}
	}
	if undone != maxUndoTurns {
		t.Fatalf("expected exactly %d undoable turns, got %d", maxUndoTurns, undone)
	}
}

// TestPropertyResolvePathSandboxInvariant verifies that when AllowOutside is
// false, Executor.resolve never returns a path escaping WorkDir, even under
// adversarial traversal sequences and symlinks.
func TestPropertyResolvePathSandboxInvariant(t *testing.T) {
	parent := t.TempDir()
	workDir := filepath.Join(parent, "work")
	outsideDir := filepath.Join(parent, "secret")
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "key.txt"), []byte("secret"), 0644); err != nil {
		t.Fatal(err)
	}
	// Create a symlink inside workDir pointing outside.
	_ = os.Symlink(outsideDir, filepath.Join(workDir, "escape_link"))

	canonWork, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		canonWork = workDir
	}
	exec := &Executor{Root: canonWork}

	candidates := []string{
		"../secret/key.txt",
		"../../etc/passwd",
		"a/b/../../../secret/key.txt",
		filepath.Join(outsideDir, "key.txt"),
		"escape_link/key.txt",
		"./escape_link/../secret/key.txt",
		"valid/nested/file.txt",
		"./ok.txt",
		"",
		".",
	}

	rng := rand.New(rand.NewSource(99))
	segments := []string{"..", ".", "a", "b", "escape_link", "secret", "file.txt"}
	for i := 0; i < 200; i++ {
		n := 1 + rng.Intn(6)
		parts := make([]string, n)
		for j := 0; j < n; j++ {
			parts[j] = segments[rng.Intn(len(segments))]
		}
		candidates = append(candidates, strings.Join(parts, "/"))
	}

	for _, c := range candidates {
		resolved, err := exec.resolve(c)
		if err != nil {
			continue
		}
		// Resolve symlinks on the returned path (or its existing parent) to verify no escape.
		checkPath := resolved
		if evaled, e := filepath.EvalSymlinks(resolved); e == nil {
			checkPath = evaled
		}
		rel, err := filepath.Rel(canonWork, checkPath)
		if err != nil {
			t.Fatalf("Rel(%q, %q) failed: %v", canonWork, checkPath, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("SANDBOX ESCAPE: resolve(%q) = %q (eval=%q) escapes workDir %q", c, resolved, checkPath, canonWork)
		}
	}
}

// FuzzResolvePathSandbox fuzzes Executor.resolve for sandbox escape counterexamples.
func FuzzResolvePathSandbox(f *testing.F) {
	f.Add("../secret")
	f.Add("a/../../b")
	f.Add("/etc/passwd")
	f.Add("normal/file.go")

	workDir := f.TempDir()
	canonWork, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		canonWork = workDir
	}
	exec := &Executor{Root: canonWork}

	f.Fuzz(func(t *testing.T, input string) {
		resolved, err := exec.resolve(input)
		if err != nil {
			return
		}
		rel, err := filepath.Rel(canonWork, resolved)
		if err != nil {
			t.Fatalf("Rel failed for %q -> %q: %v", input, resolved, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("SANDBOX ESCAPE: resolve(%q) = %q escapes %q", input, resolved, canonWork)
		}
	})
}
