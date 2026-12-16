package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"nook/internal/buildinfo"
	"nook/internal/session"
)

func runPrintModeWithStdin(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, append([]string{"-test.run=^TestPrintModeProcessHelper$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "NOOK_PRINT_HELPER=1")
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.String(), err
}

func TestPrintModePipedStdinAndJSONOutput(t *testing.T) {
	srv, _ := startCLIFreshStepServer(t, 0)
	root, cfgPath := writeCLITestConfig(t, srv.URL)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	t.Run("json_output_with_piped_context", func(t *testing.T) {
		out, err := runPrintModeWithStdin(t, "diff --git a/x.go b/x.go\n",
			"-config", cfgPath, "-root", root, "-output-format", "json", "-p", "review this")
		if err != nil {
			t.Fatalf("err=%v stdout=%s", err, out)
		}
		// Test helper exits via Go's testing runner which appends "PASS\n" after main().
		line, rest, _ := strings.Cut(out, "\n")
		if strings.TrimSpace(rest) != "PASS" {
			t.Fatalf("unexpected trailing stdout after JSON line: %q", rest)
		}
		var res printJSONResult
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			t.Fatalf("stdout is not pure JSON: %v\nraw=%q", err, out)
		}
		if res.Text != "cli-done" || res.Model != "m" || res.API != "chat" || res.Session == "" || res.Error != "" {
			t.Fatalf("unexpected JSON result: %+v", res)
		}
		if res.Usage.TotalTokens != 23 {
			t.Fatalf("usage = %+v, want TotalTokens=23", res.Usage)
		}
		hist, err := session.Load(res.Session)
		if err != nil || len(hist) == 0 || !strings.Contains(hist[0].Content, "[stdin]\ndiff --git a/x.go b/x.go") {
			t.Fatalf("expected piped stdin in saved prompt, got %+v, err=%v", hist, err)
		}
	})

	t.Run("dash_reads_prompt_from_stdin", func(t *testing.T) {
		out, err := runPrintModeWithStdin(t, "task from pipe\n",
			"-config", cfgPath, "-root", root, "-output-format", "json", "-p", "-")
		if err != nil {
			t.Fatalf("err=%v stdout=%s", err, out)
		}
		line, _, _ := strings.Cut(out, "\n")
		var res printJSONResult
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			t.Fatalf("parse json: %v (%q)", err, out)
		}
		if res.Text != "cli-done" {
			t.Fatalf("text = %q, want cli-done", res.Text)
		}
		hist, err := session.Load(res.Session)
		if err != nil || len(hist) == 0 || hist[0].Content != "task from pipe" {
			t.Fatalf("expected prompt from stdin, got %+v, err=%v", hist, err)
		}
	})

	t.Run("doctor_reports_valid_config", func(t *testing.T) {
		var buf bytes.Buffer
		if err := runDoctor(&buf, root, cfgPath); err != nil {
			t.Fatalf("runDoctor failed: %v\n%s", err, buf.String())
		}
		got := buf.String()
		if !strings.Contains(got, "config status:  OK") || !strings.Contains(got, "mock (api=chat model=m): OK") {
			t.Fatalf("unexpected doctor output:\n%s", got)
		}
	})

	t.Run("version_string_with_commit", func(t *testing.T) {
		origVer, origCommit := buildinfo.Version, buildinfo.Commit
		defer func() { buildinfo.Version, buildinfo.Commit = origVer, origCommit }()
		buildinfo.Version, buildinfo.Commit = "v1.2.3", "abc1234"
		if got := versionString(); got != "nookcode v1.2.3 (abc1234)" {
			t.Fatalf("versionString() = %q", got)
		}
		buildinfo.Commit = ""
		if got := versionString(); got != "nookcode v1.2.3" {
			t.Fatalf("versionString() = %q", got)
		}
	})

	t.Run("repl_interrupter_cancels_turn_then_repl", func(t *testing.T) {
		replCtx, replCancel := context.WithCancel(context.Background())
		defer replCancel()
		var buf bytes.Buffer
		intr := &replInterrupter{replCancel: replCancel, out: &buf}

		turnCtx, endTurn := intr.beginTurn(replCtx)
		if !intr.interrupt() {
			t.Fatal("expected interrupt during active turn to return true")
		}
		if turnCtx.Err() == nil {
			t.Fatal("expected active turn context to be cancelled")
		}
		if replCtx.Err() != nil {
			t.Fatal("REPL context must stay alive when cancelling an active turn")
		}
		endTurn()

		if intr.interrupt() {
			t.Fatal("expected interrupt while idle to exit REPL, not cancel turn")
		}
		if replCtx.Err() == nil {
			t.Fatal("expected idle interrupt to cancel REPL context")
		}
	})
}
