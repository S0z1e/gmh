//go:build darwin

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocateAndProbeSandboxDarwin(t *testing.T) {
	bin, err := LocateAndProbeSandbox()
	if err != nil {
		t.Fatalf("LocateAndProbeSandbox() failed: %v", err)
	}
	if filepath.Base(bin) != "sandbox-exec" {
		t.Fatalf("sandbox binary = %q, want sandbox-exec", bin)
	}
}

func TestBashSeatbeltSandboxDarwinEnforcesWorkspaceWrites(t *testing.T) {
	bin, err := LocateAndProbeSandbox()
	if err != nil {
		t.Skipf("sandbox-exec unavailable: %v", err)
	}
	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "escape.txt")

	e := &Executor{Root: root, Sandbox: true, BwrapPath: bin}
	ctx := context.Background()

	// 1. Writing inside workspace root must succeed.
	if out, err := e.Bash(ctx, BashArgs{Command: "printf ok > inside.txt && cat inside.txt"}); err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("write inside workspace failed: out=%q err=%v", out, err)
	}
	got, err := os.ReadFile(filepath.Join(root, "inside.txt"))
	if err != nil || string(got) != "ok" {
		t.Fatalf("inside.txt = %q, err=%v", got, err)
	}

	// 2. Writing to TMPDIR inside sandbox must succeed.
	if out, err := e.Bash(ctx, BashArgs{Command: `printf tmp > "$TMPDIR/work.txt" && cat "$TMPDIR/work.txt"`}); err != nil || !strings.Contains(out, "tmp") {
		t.Fatalf("write to TMPDIR failed: out=%q err=%v", out, err)
	}

	// 3. Writing outside workspace root must be blocked by macOS Seatbelt kernel!
	if out, err := e.Bash(ctx, BashArgs{Command: "printf pwned > " + outsideFile}); err == nil {
		t.Fatalf("write outside workspace unexpectedly succeeded! out=%q", out)
	}
	if _, statErr := os.Stat(outsideFile); !os.IsNotExist(statErr) {
		t.Fatalf("outside file was created despite Seatbelt sandbox: %v", statErr)
	}

	// 4. Writing to /tmp directly must also be blocked!
	tmpProbe := filepath.Join("/tmp", "gmh-seatbelt-escape-probe.txt")
	t.Cleanup(func() { _ = os.Remove(tmpProbe) })
	if out, err := e.Bash(ctx, BashArgs{Command: "printf pwned > " + tmpProbe}); err == nil {
		t.Fatalf("write to /tmp unexpectedly succeeded! out=%q", out)
	}
	if _, statErr := os.Stat(tmpProbe); !os.IsNotExist(statErr) {
		t.Fatalf("/tmp escape file was created despite Seatbelt sandbox: %v", statErr)
	}
}
