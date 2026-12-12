package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyPatchMultiFileAddUpdateMoveDelete(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("a.go", "package main\n\nfunc one() int {\n\treturn 1\n}\n\nfunc two() int {\n\treturn 2\n}\n")
	mustWrite("old.txt", "line1\nline2\n")
	mustWrite("obsolete.txt", "bye\n")

	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Add File: sub/added.txt",
		"+hello",
		"+world",
		"*** Update File: a.go",
		"@@ func one() int {",
		" func one() int {",
		"-\treturn 1",
		"+\treturn 10",
		" }",
		"@@ func two() int {",
		" func two() int {",
		"-\treturn 2",
		"+\treturn 20",
		" }",
		"*** Update File: old.txt",
		"*** Move to: renamed/new.txt",
		"@@",
		" line1",
		"-line2",
		"+line2-updated",
		"*** Delete File: obsolete.txt",
		"*** End Patch",
	}, "\n")

	exec := &Executor{Root: root}
	argsJSON, _ := json.Marshal(ApplyPatchArgs{Patch: patch})
	res, err := exec.Dispatch(context.Background(), ApplyPatchTool, string(argsJSON))
	if err != nil {
		t.Fatalf("ApplyPatch failed: %v", err)
	}
	if res.Count != 4 {
		t.Fatalf("Count = %d, want 4; text=%s", res.Count, res.Text)
	}

	gotAdded, err := os.ReadFile(filepath.Join(root, "sub/added.txt"))
	if err != nil || string(gotAdded) != "hello\nworld\n" {
		t.Fatalf("sub/added.txt = %q, err=%v", string(gotAdded), err)
	}
	gotA, err := os.ReadFile(filepath.Join(root, "a.go"))
	if err != nil || !strings.Contains(string(gotA), "return 10") || !strings.Contains(string(gotA), "return 20") {
		t.Fatalf("a.go = %q, err=%v", string(gotA), err)
	}
	if _, err := os.Stat(filepath.Join(root, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old.txt should have been moved away")
	}
	gotMoved, err := os.ReadFile(filepath.Join(root, "renamed/new.txt"))
	if err != nil || string(gotMoved) != "line1\nline2-updated\n" {
		t.Fatalf("renamed/new.txt = %q, err=%v", string(gotMoved), err)
	}
	if _, err := os.Stat(filepath.Join(root, "obsolete.txt")); !os.IsNotExist(err) {
		t.Fatalf("obsolete.txt should have been deleted")
	}
}

func TestApplyPatchAtomicOnHunkFailure(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "first.txt"), []byte("alpha\nbeta\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "second.txt"), []byte("one\ntwo\n"), 0644); err != nil {
		t.Fatal(err)
	}

	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Add File: never-created.txt",
		"+should not exist",
		"*** Update File: first.txt",
		"@@",
		"-alpha",
		"+ALPHA",
		" beta",
		"*** Update File: second.txt",
		"@@",
		"-DOES_NOT_MATCH",
		"+nope",
		"*** End Patch",
	}, "\n")

	exec := &Executor{Root: root}
	if _, err := exec.ApplyPatch(context.Background(), ApplyPatchArgs{Patch: patch}); err == nil {
		t.Fatal("expected error for non-matching second hunk")
	}

	// Verify ZERO files were modified or created!
	if _, err := os.Stat(filepath.Join(root, "never-created.txt")); !os.IsNotExist(err) {
		t.Fatalf("never-created.txt should not exist after failed patch")
	}
	gotFirst, err := os.ReadFile(filepath.Join(root, "first.txt"))
	if err != nil || string(gotFirst) != "alpha\nbeta\n" {
		t.Fatalf("first.txt was modified despite failed patch: %q", string(gotFirst))
	}
}

func TestApplyPatchRejectsEscapeAndPreservesCRLF(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "win.txt"), []byte("one\r\ntwo\r\n"), 0644); err != nil {
		t.Fatal(err)
	}
	exec := &Executor{Root: root}

	// Traversal must fail.
	bad := "*** Begin Patch\n*** Add File: ../escape.txt\n+bad\n*** End Patch"
	if _, err := exec.ApplyPatch(context.Background(), ApplyPatchArgs{Patch: bad}); err == nil {
		t.Fatal("expected workspace escape error")
	}

	// CRLF must be preserved on update.
	good := "*** Begin Patch\n*** Update File: win.txt\n@@\n one\n-two\n+TWO\n*** End Patch"
	if _, err := exec.ApplyPatch(context.Background(), ApplyPatchArgs{Patch: good}); err != nil {
		t.Fatalf("CRLF patch failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "win.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "one\r\nTWO\r\n" {
		t.Fatalf("CRLF not preserved: %q", string(got))
	}

	// Protected path extraction includes Move to target.
	protPatch := "*** Begin Patch\n*** Update File: safe.txt\n*** Move to: .harness.json\n*** End Patch"
	paths := PatchTargetPaths(protPatch)
	found := false
	for _, p := range paths {
		if IsProtectedWorkspacePath(root, p) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected protected path detected in %v", paths)
	}
}
