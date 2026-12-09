package main

import (
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"minimalharness/internal/session"
	"minimalharness/internal/workspace"
)

func TestPrintModeProcessHelper(t *testing.T) {
	if os.Getenv("GMH_PRINT_HELPER") != "1" {
		return
	}
	os.Args = append([]string{"harness"}, flag.Args()...)
	main()
}

func runPrintMode(t *testing.T, args ...string) (string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, append([]string{"-test.run=^TestPrintModeProcessHelper$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "GMH_PRINT_HELPER=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestPrintModeFailureReturnsNonzero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "test provider rejected request", http.StatusBadRequest)
	}))
	defer srv.Close()
	root, config := writeCLITestConfig(t, srv.URL)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	out, err := runPrintMode(t, "-p", "task", "--root", root, "--config", config)
	if err == nil || !strings.Contains(out, "test provider rejected request") {
		t.Fatalf("failed print returned success or wrong failure: %v %s", err, out)
	}
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
		t.Fatalf("exit=%v %s", err, out)
	}
}

func TestPrintModeArguments(t *testing.T) {
	const task = "look at this project and add a test"
	srv, calls := startCLIFreshStepServer(t, 0)
	root, config := writeCLITestConfig(t, srv.URL)
	target, err := workspace.Identify(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_MODEL", "m")
	t.Setenv("OPENAI_API_MODE", "chat")

	t.Run("quick_start", func(t *testing.T) {
		out, err := runPrintMode(t, "-config", config, "-session", "quick-start", "-root", root, "-p", task)
		if err != nil || !strings.Contains(out, " root="+target.Path+" ") {
			t.Fatalf("expected successful run in %q, got %v\n%s", target.Path, err, out)
		}
		history, err := session.Load("quick-start")
		if err != nil {
			t.Fatal(err)
		}
		if len(history) == 0 || history[0].Role != "user" || history[0].Content != task {
			t.Fatalf("expected saved task %q, got %+v", task, history)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("provider requests = %d, want 1", got)
		}
	})

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"misordered_root", []string{"-p", "-root", root, task}},
		{"trailing_subcommand", []string{"-p", task, "usage-status"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			out, err := runPrintMode(t, append([]string{"-config", config}, tc.args...)...)
			if _, ok := err.(*exec.ExitError); !ok || !strings.Contains(out, `-root /path/to/project -p "your task"`) {
				t.Errorf("expected a usage error showing the correct invocation, got %v\n%s", err, out)
			}
			if got := calls.Load() - before; got != 0 {
				t.Errorf("provider requests = %d, want 0", got)
			}
		})
	}
}
