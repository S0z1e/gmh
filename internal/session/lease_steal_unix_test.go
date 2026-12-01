//go:build linux || darwin

package session

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestStealContinuesStoppedOwner(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestWriterLeaseProcessHelper$")
	child.Env = append(os.Environ(), "GMH_LEASE_HELPER=stall", "GMH_LEASE_ROOT="+root, "HOME="+home, "USERPROFILE="+home)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	line := bufio.NewScanner(stdout)
	if !line.Scan() || line.Text() != "ready" {
		t.Fatalf("stalled writer did not start: %q (%v)", line.Text(), line.Err())
	}
	if !line.Scan() || line.Text() == "" {
		t.Fatalf("stalled writer did not publish its process identity: %q", line.Text())
	}
	if err := child.Process.Signal(unix.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		stopped, serr := processStopped(child.Process.Pid)
		if serr != nil {
			t.Fatal(serr)
		}
		if stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child was not stopped")
		}
		time.Sleep(10 * time.Millisecond)
	}

	stolen, err := StealSession("shared", root, false)
	if err != nil {
		t.Fatalf("steal stopped owner: %v", err)
	}
	defer stolen.Close()
	waitErr := child.Wait()
	if waitErr == nil {
		t.Fatal("stopped owner exited cleanly")
	}
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok || exitErr.Success() {
		t.Fatalf("stopped owner was not signalled: %v", waitErr)
	}
}

func TestStealRefusesRecoveredHeartbeatBeforeKill(t *testing.T) {
	origTerm := lockStealTermWait
	origKill := lockStealKillWait
	lockStealTermWait = 300 * time.Millisecond
	lockStealKillWait = 300 * time.Millisecond
	t.Cleanup(func() {
		lockStealTermWait = origTerm
		lockStealKillWait = origKill
	})

	home := t.TempDir()
	setTestHome(t, home)
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestWriterLeaseProcessHelper$")
	child.Env = append(os.Environ(), "GMH_LEASE_HELPER=resist", "GMH_LEASE_ROOT="+root, "HOME="+home, "USERPROFILE="+home)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	line := bufio.NewScanner(stdout)
	if !line.Scan() || line.Text() != "ready" {
		t.Fatalf("resistant writer did not start: %q (%v)", line.Text(), line.Err())
	}
	if !line.Scan() || line.Text() == "" {
		t.Fatalf("resistant writer did not publish its process identity: %q", line.Text())
	}

	if _, err := StealSession("shared", root, false); err == nil || !errors.Is(err, ErrSessionBusy) || !strings.Contains(err.Error(), "still active") {
		t.Fatalf("recovered heartbeat steal = %v, want an active-owner refusal", err)
	}
	if !line.Scan() || line.Text() != "refreshed" {
		t.Fatalf("resistant writer did not confirm its post-SIGTERM refresh: %q (%v)", line.Text(), line.Err())
	}
	if err := child.Process.Signal(unix.Signal(0)); err != nil {
		t.Fatalf("recovered owner was killed: %v", err)
	}
	// EOF, not another signal, is what lets the helper leave.
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatalf("resistant writer did not exit after stdin closed: %v", err)
	}
}
