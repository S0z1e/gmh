//go:build !windows

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBashTimeoutKillsGrandchild(t *testing.T) {
	root := t.TempDir()
	pidFile := filepath.Join(root, "grandchild.pid")
	e := &Executor{Root: root, OutputDir: t.TempDir()}
	start := time.Now()
	_, err := e.Bash(context.Background(), BashArgs{
		Command: `sleep 30 & echo $! > ` + pidFile + `; wait`,
		Timeout: 2,
	})
	elapsed := time.Since(start)
	if elapsed > 10*time.Second {
		t.Fatalf("bash call took %v, want it to return near the 2s timeout", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v, want a timeout", err)
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatal(err)
	}
	// Process death lags the kill by a scheduling quantum: Wait
	// returns when bash dies, but the grandchild's task may not
	// have finished dying yet (seen under load in the full run).
	// Poll briefly; a zombie counts as dead — it is dead, just
	// unreaped by init.
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild pid %d still alive after the timeout kill", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
