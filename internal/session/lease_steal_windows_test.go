package session

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"minimalharness/internal/llm"
)

// The live cases supply a real process handle with limited rights. Windows
// denies GetProcessTimes or TerminateProcess on that handle. Exit and
// replacement cases inject OpenProcess errors to control the handoff timing.
// All cases use real kernel writer locks and run under a single account.
func TestWindowsStealAfterAccessDenied(t *testing.T) {
	const query = windowsProcessSynchronize | windowsProcessQueryLimited
	for _, op := range []struct {
		name, reason, deniedCall string
		requested, granted       int
	}{
		{"query", "cannot verify identity", "read process creation time", query, windowsProcessSynchronize},
		{"termination", "cannot terminate verified stalled owner", "TerminateProcess", query | windowsProcessTerminate, query},
	} {
		for _, outcome := range []string{"live", "exit", "replacement"} {
			t.Run(op.name+"/"+outcome, func(t *testing.T) {
				setTestHome(t, t.TempDir())
				root := t.TempDir()
				seed, err := Open("shared", OpenOptions{Workspace: root})
				if err != nil {
					t.Fatal(err)
				}
				defer seed.Close()
				if err := seed.Append(llm.Message{Role: "user", Content: "before handoff"}); err != nil {
					t.Fatal(err)
				}
				if err := seed.Close(); err != nil {
					t.Fatal(err)
				}
				holder, input := startWindowsLeaseHolder(t, root, "stall")
				wantPID := holder.Process.Pid
				openProcess := openWriterProcessFn
				defer func() { openWriterProcessFn = openProcess }()
				calls := 0
				openWriterProcessFn = func(pid, access int) (syscall.Handle, error) {
					if pid != holder.Process.Pid || access != op.requested {
						if access&windowsProcessTerminate != 0 {
							t.Fatalf("unexpected termination attempt for pid %d", pid)
						}
						return openProcess(pid, access)
					}
					calls++
					switch outcome {
					case "live":
						return openProcess(pid, op.granted)
					case "exit":
						// Crash our helper independently of the steal. The
						// kernel releases its locks as the process exits.
						timer := time.AfterFunc(100*time.Millisecond, func() { _ = holder.Process.Kill() })
						t.Cleanup(func() { timer.Stop() })
					case "replacement":
						if err := input.Close(); err != nil {
							t.Fatal(err)
						}
						if err := holder.Wait(); err != nil {
							t.Fatal(err)
						}
						replacement, _ := startWindowsLeaseHolder(t, root, "lease-only")
						wantPID = replacement.Process.Pid
					}
					return 0, syscall.ERROR_ACCESS_DENIED
				}

				store, err := StealSession("shared", root, false)
				if store != nil {
					defer store.Close()
				}
				if calls != 1 {
					t.Fatalf("expected one %s attempt, got %d", op.name, calls)
				}
				if outcome == "exit" {
					if err != nil || store == nil {
						t.Fatalf("confirmed handoff: %v", err)
					}
					history, err := store.Load()
					if err != nil || len(history) != 1 || history[0].Content != "before handoff" {
						t.Fatalf("resumed history = %v, %v", history, err)
					}
					if err := store.Append(llm.Message{Role: "user", Content: "after handoff"}); err != nil {
						t.Fatal(err)
					}
					wantPID = os.Getpid()
				} else {
					if store != nil || !errors.Is(err, ErrSessionBusy) || !errors.Is(err, syscall.ERROR_ACCESS_DENIED) || !strings.Contains(err.Error(), op.reason) {
						t.Fatalf("expected %s denial, got %v", op.name, err)
					}
					if outcome == "live" && (!strings.Contains(err.Error(), op.deniedCall) || !strings.Contains(err.Error(), "owning Windows account")) {
						t.Fatalf("missing denied operation or recovery instructions: %v", err)
					}
					if outcome == "replacement" && !strings.Contains(err.Error(), fmt.Sprintf("writer record changed to pid=%d", wantPID)) {
						t.Fatalf("missing replacement owner: %v", err)
					}
				}
				other, err := Open("shared", OpenOptions{Workspace: root, Existing: true})
				if other != nil {
					other.Close()
					t.Fatal("a second writer opened the session")
				}
				if !errors.Is(err, ErrSessionBusy) || !strings.Contains(err.Error(), fmt.Sprintf("pid=%d ", wantPID)) {
					t.Fatalf("expected exclusive writer pid=%d, got %v", wantPID, err)
				}
			})
		}
	}
}

func TestWindowsStealTimesOutOnHeldKernelLock(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	holder, err := Open("shared", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	holder.stopHeartbeat()
	// Even a confirmed missing PID cannot release another handle's byte lock.
	owner := LockOwner{PID: 1<<30 - 1, ProcessStarted: "win:1:missing"}
	if err := writeLockOwner(holder.writer, owner); err != nil {
		t.Fatal(err)
	}
	originalWait := lockStealKillWait
	lockStealKillWait = 50 * time.Millisecond
	defer func() { lockStealKillWait = originalWait }()
	store, err := StealSession("shared", root, false)
	if store != nil {
		store.Close()
		t.Fatal("a dead owner record allowed a second writer")
	}
	if !errors.Is(err, ErrSessionBusy) || errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "timed out waiting for the kernel writer lock") {
		t.Fatalf("expected a kernel lock timeout, got %v", err)
	}
}

func startWindowsLeaseHolder(t *testing.T, root, mode string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWriterLeaseProcessHelper$")
	cmd.Env = append(os.Environ(), "GMH_LEASE_HELPER="+mode, "GMH_LEASE_ROOT="+root)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = input.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	lines := bufio.NewScanner(output)
	if !lines.Scan() || lines.Text() != "ready" {
		t.Fatalf("%s holder did not acquire its lease: %q (%v)", mode, lines.Text(), lines.Err())
	}
	return cmd, input
}
