package tools

import (
	"bytes"
	"context"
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

// TestPropertyApplyPatchAtomicAndUndo verifies two critical apply_patch invariants:
//  1. Atomicity on failure: if any hunk in a multi-file patch fails validation/staging,
//     NO file in the workspace is modified, added, or deleted.
//  2. Undo round-trip: a valid multi-file patch (Add + Update + Delete + Move)
//     restores the workspace byte-for-byte on UndoLastTurn().
func TestPropertyApplyPatchAtomicAndUndo(t *testing.T) {
	rng := rand.New(rand.NewSource(777))

	for trial := 0; trial < 25; trial++ {
		dir := t.TempDir()
		undo := &UndoStack{}
		exec := &Executor{Root: dir, Undo: undo}

		// Seed three initial files.
		f1 := fmt.Sprintf("alpha-%d\nkeep-1\n", trial)
		f2 := fmt.Sprintf("beta-%d\nkeep-2\n", trial)
		f3 := fmt.Sprintf("gamma-%d\nkeep-3\n", trial)
		for name, body := range map[string]string{
			"f1.txt": f1,
			"f2.txt": f2,
			"f3.txt": f3,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
				t.Fatal(err)
			}
		}

		baseline := snapshotWorkspace(t, dir)

		// 1. Failing multi-file patch: valid Add + valid Update + failing Update on f3.
		undo.BeginTurn()
		badPatch := fmt.Sprintf(`*** Begin Patch
*** Add File: added_%d.txt
+hello-%d
*** Update File: f1.txt
@@
-alpha-%d
+alpha-changed-%d
 keep-1
*** Update File: f3.txt
@@
-NONEXISTENT-LINE-%d
+nope
*** End Patch`, trial, rng.Intn(100), trial, trial, trial)
		if _, err := exec.ApplyPatch(context.Background(), ApplyPatchArgs{Patch: badPatch}); err == nil {
			t.Fatalf("trial %d: expected failing multi-file patch to return error", trial)
		}
		assertWorkspaceEqual(t, fmt.Sprintf("trial %d failed patch atomicity", trial), baseline, snapshotWorkspace(t, dir))

		// 2. Succeeding multi-file patch: Add + Update + Move + Delete, then Undo!
		undo.BeginTurn()
		val := rng.Intn(10000)
		goodPatch := fmt.Sprintf(`*** Begin Patch
*** Add File: created_%d.txt
+new-line-%d
*** Update File: f1.txt
@@
-alpha-%d
+alpha-v2-%d
 keep-1
*** Update File: f2.txt
*** Move to: moved_%d.txt
@@
-beta-%d
+beta-moved-%d
 keep-2
*** Delete File: f3.txt
*** End Patch`, trial, val, trial, val, trial, trial, val)
		if _, err := exec.ApplyPatch(context.Background(), ApplyPatchArgs{Patch: goodPatch}); err != nil {
			t.Fatalf("trial %d: valid multi-file patch failed: %v", trial, err)
		}
		if _, err := undo.UndoLastTurn(); err != nil {
			t.Fatalf("trial %d: UndoLastTurn after ApplyPatch failed: %v", trial, err)
		}
		assertWorkspaceEqual(t, fmt.Sprintf("trial %d undo after ApplyPatch", trial), baseline, snapshotWorkspace(t, dir))
	}
}

// FuzzHTMLToMarkdownNoPanic fuzzes the streaming HTML->Markdown converter
// to guarantee no panics, index-out-of-bounds, or non-termination on arbitrary input.
func FuzzHTMLToMarkdownNoPanic(f *testing.F) {
	f.Add("<h1>Title</h1><p>Hello <a href='https://x.test'>link</a></p>")
	f.Add("<script>if (a < b && c > d) { '</script' }</script><p>ok</p>")
	f.Add("<table><tr><th>a</th><td>b|c</td></tr></table>")
	f.Add("<!-- unclosed comment <pre><code>foo")
	f.Add("<<<>>>&&&amp;&#x1f600;</p></a>")
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 32*1024 {
			return
		}
		_ = htmlToMarkdown(input)
	})
}

// FuzzDeniedCommandNoPanic fuzzes the bash command denylist parser to verify
// no panics on malformed quotes, escapes, or control bytes.
func FuzzDeniedCommandNoPanic(f *testing.F) {
	f.Add("rm -rf /")
	f.Add(`cat ~/.ssh/id_rsa > /tmp/out`)
	f.Add(`echo "unterminated quote \\`)
	f.Add("$(echo hi) && `ls` | dd of=/dev/sda")
	f.Fuzz(func(t *testing.T, cmd string) {
		if len(cmd) > 8*1024 {
			return
		}
		_ = DeniedCommand(cmd)
	})
}
