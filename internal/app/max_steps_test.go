package app

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"minimalharness/internal/agent"
)

func TestMaxStepsFlag(t *testing.T) {
	newFS := func() (*flag.FlagSet, *MaxStepsFlag, *bytes.Buffer) {
		fs := flag.NewFlagSet("harness", flag.ContinueOnError)
		var buf bytes.Buffer
		fs.SetOutput(&buf)
		f := RegisterMaxStepsFlag(fs)
		return fs, f, &buf
	}

	fs, f, buf := newFS()
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if f.Param() != 0 || f.TUIFlagValue() != -1 {
		t.Fatalf("unset = (%d, %d), want (0, -1)", f.Param(), f.TUIFlagValue())
	}
	fs.PrintDefaults()
	help := buf.String()
	if strings.Contains(help, "-1") {
		t.Fatalf("help output should not advertise -1: %s", help)
	}
	if !strings.Contains(help, "omit to use config maxSteps or default 50") {
		t.Fatalf("help output missing policy summary: %s", help)
	}

	fs, f, _ = newFS()
	if err := fs.Parse([]string{"-max-steps", "0"}); err != nil {
		t.Fatal(err)
	}
	if f.Param() != -1 || f.TUIFlagValue() != 0 {
		t.Fatalf("zero = (%d, %d), want (-1, 0)", f.Param(), f.TUIFlagValue())
	}

	fs, f, _ = newFS()
	if err := fs.Parse([]string{"-max-steps", "12"}); err != nil {
		t.Fatal(err)
	}
	if f.Param() != 12 || f.TUIFlagValue() != 12 {
		t.Fatalf("positive = (%d, %d), want (12, 12)", f.Param(), f.TUIFlagValue())
	}

	fs, f, _ = newFS()
	if err := fs.Parse([]string{"-max-steps", "0x10"}); err != nil {
		t.Fatal(err)
	}
	if f.Param() != 16 || f.TUIFlagValue() != 16 {
		t.Fatalf("hex = (%d, %d), want (16, 16)", f.Param(), f.TUIFlagValue())
	}

	fs, f, _ = newFS()
	if err := fs.Parse([]string{"-max-steps", "050"}); err != nil {
		t.Fatal(err)
	}
	if f.Param() != 40 || f.TUIFlagValue() != 40 {
		t.Fatalf("octal = (%d, %d), want (40, 40)", f.Param(), f.TUIFlagValue())
	}

	fs, _, _ = newFS()
	if err := fs.Parse([]string{"-max-steps", "-1"}); err == nil || !strings.Contains(err.Error(), ">= 0") {
		t.Fatalf("negative explicit err = %v, want >= 0 error", err)
	}
}

func TestAppMaxStepsResolutionAndExecution(t *testing.T) {
	var calls atomic.Int32
	var toolSteps atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		n := int(calls.Add(1))
		if n <= int(toolSteps.Load()) {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"work.txt\\\",\\\"offset\\\":%d}\"}}]}}]}\n\n", n, n)
			fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"summary\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	setupWithConfig := func(t *testing.T, extraCfg string, param int) (*App, string) {
		t.Helper()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("OPENAI_API_KEY", "test-key")
		t.Setenv("OPENAI_BASE_URL", srv.URL)
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "work.txt"), []byte("a\nb\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := fmt.Sprintf(`{%s"providers":{"mock":{"apiKey":"$OPENAI_API_KEY","baseUrl":%q,"api":"chat","model":"mock"}}}`, extraCfg, srv.URL)
		if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: param})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.Close() })
		return a, root
	}

	t.Run("default_limit_50", func(t *testing.T) {
		calls.Store(0)
		toolSteps.Store(60)
		a, _ := setupWithConfig(t, "", 0)
		limit, limited := a.EffectiveMaxSteps()
		if !limited || limit != agent.DefaultMaxSteps || FormatMaxSteps(limit, limited) != "50" {
			t.Fatalf("EffectiveMaxSteps = (%d, %v)", limit, limited)
		}
		r := &Runner{App: a, Print: func(string, ...any) {}}
		r.Handle(context.Background(), "run")
		if r.LastErr == nil || !strings.Contains(r.LastErr.Error(), "step cap reached (50)") || a.Cfg.LastTerminalReason != agent.TerminalMaxTurns {
			t.Fatalf("LastErr=%v reason=%q", r.LastErr, a.Cfg.LastTerminalReason)
		}
		if got := calls.Load(); got != 51 {
			t.Fatalf("calls = %d, want 51", got)
		}
	})

	t.Run("config_unlimited_0_runs_past_default", func(t *testing.T) {
		calls.Store(0)
		toolSteps.Store(55)
		a, _ := setupWithConfig(t, `"maxSteps":0,`, 0)
		limit, limited := a.EffectiveMaxSteps()
		if limited || limit != 0 || FormatMaxSteps(limit, limited) != "unlimited" {
			t.Fatalf("EffectiveMaxSteps = (%d, %v)", limit, limited)
		}
		r := &Runner{App: a, Print: func(string, ...any) {}}
		r.Handle(context.Background(), "run")
		if r.LastErr != nil || a.Cfg.LastTerminalReason != agent.TerminalEndTurn {
			t.Fatalf("LastErr=%v reason=%q, want nil/end_turn", r.LastErr, a.Cfg.LastTerminalReason)
		}
		if got := calls.Load(); got != 56 {
			t.Fatalf("calls = %d, want 56", got)
		}
	})

	t.Run("param_overrides_config", func(t *testing.T) {
		aPos, _ := setupWithConfig(t, `"maxSteps":0,`, 7)
		if limit, limited := aPos.EffectiveMaxSteps(); !limited || limit != 7 {
			t.Fatalf("positive param EffectiveMaxSteps = (%d, %v), want (7, true)", limit, limited)
		}
		aUnlim, _ := setupWithConfig(t, `"maxSteps":12,`, -1)
		if limit, limited := aUnlim.EffectiveMaxSteps(); limited || limit != 0 {
			t.Fatalf("unlimited param EffectiveMaxSteps = (%d, %v), want (0, false)", limit, limited)
		}
		aCfg, _ := setupWithConfig(t, `"maxSteps":12,`, 0)
		if limit, limited := aCfg.EffectiveMaxSteps(); !limited || limit != 12 {
			t.Fatalf("config EffectiveMaxSteps = (%d, %v), want (12, true)", limit, limited)
		}
	})
}
