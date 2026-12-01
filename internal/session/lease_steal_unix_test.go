//go:build linux || darwin

package session

import (
	"bufio"
	"os"
	"os/exec"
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
