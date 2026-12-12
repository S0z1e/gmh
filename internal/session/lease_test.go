package session

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"velorax/internal/llm"
)

func TestWriterLeaseSurvivesRewriteRenameAndClose(t *testing.T) {
	setTestHome(t, t.TempDir())
	s, err := New("owned")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkBusy := func(id string) {
		t.Helper()
		other, err := New(id)
		if err == nil {
			other.Close()
			t.Fatalf("second writer opened %s", id)
		}
		if !strings.Contains(err.Error(), "already open for writing") {
			t.Fatal(err)
		}
	}
	checkBusy("owned")
	if err := s.Append(llm.Message{Role: "user", Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(s.ID); err != nil || len(got) != 1 {
		t.Fatalf("read-only reader: %v %v", got, err)
	}
	for _, action := range []func() error{
		func() error { return RenameSession("owned", "other") },
		func() error { return DeleteSession("owned") },
	} {
		if err := action(); err == nil {
			t.Fatal("changed another writer's session")
		}
	}
	if err := s.Rewrite([]llm.Message{{Role: "user", Content: "rewritten"}}); err != nil {
		t.Fatal(err)
	}
	checkBusy("owned")
	if err := s.Rename("renamed"); err != nil {
		t.Fatal(err)
	}
	checkBusy("renamed")
	// The old name is now free, but the new name stays owned.
	old, err := New("owned")
	if err != nil {
		t.Fatal(err)
	}
	old.Close()
	if err := s.Rename("bad/id"); err == nil {
		t.Fatal("invalid rename succeeded")
	}
	checkBusy("renamed")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New("renamed")
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}

func TestWriterLeaseCaseAliases(t *testing.T) {
	setTestHome(t, t.TempDir())
	s, err := New("lower")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, aliasErr := os.Stat(filepath.Join(Dir(), "LOWER.jsonl"))
	other, err := New("LOWER")
	if aliasErr == nil {
		if err == nil {
			other.Close()
			t.Fatal("case alias bypassed lease")
		}
	} else {
		if err != nil {
			t.Fatal(err)
		}
		other.Close()
	}
}

func TestWriterLeaseProcessHelper(t *testing.T) {
	mode := os.Getenv("VELORAX_LEASE_HELPER")
	if mode == "" {
		return
	}
	workspace := os.Getenv("VELORAX_LEASE_ROOT")
	if workspace == "" {
		workspace = "."
	}
	s, err := Open("shared", OpenOptions{Workspace: workspace})
	if mode == "busy" {
		if err == nil {
			s.Close()
			t.Fatal("competing process opened session")
		}
		if !strings.Contains(err.Error(), "already open for writing") {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fmt.Println("ready")
	var b [1]byte
	_, _ = os.Stdin.Read(b[:])
}

func TestWriterLeaseAcrossProcesses(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWriterLeaseProcessHelper$")
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "VELORAX_LEASE_HELPER=hold")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		_ = cmd.Wait()
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("helper ready = %q, %v", line, err)
	}
	busy := exec.Command(exe, "-test.run=^TestWriterLeaseProcessHelper$")
	busy.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "VELORAX_LEASE_HELPER=busy")
	if out, err := busy.CombinedOutput(); err != nil {
		t.Fatalf("busy check failed: %v\n%s", err, out)
	}
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("holder exit: %v", err)
	}
	s, err := New("shared")
	if err != nil {
		t.Fatalf("reopen after holder exit: %v", err)
	}
	s.Close()
}
