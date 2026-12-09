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
	if !strings.Contains(help, "050=40") || !strings.Contains(help, "0x10=16") {
		t.Fatalf("help output missing Go base-0 integer syntax examples: %s", help)
	}

	cases := []struct {
		name        string
		arg         string
		wantParam   int
		wantTUI     int
		wantStr     string
		wantErrText string
	}{
		{name: "zero_unlimited", arg: "0", wantParam: -1, wantTUI: 0, wantStr: "0"},
		{name: "decimal_positive", arg: "12", wantParam: 12, wantTUI: 12, wantStr: "12"},
		{name: "leading_zero_octal", arg: "050", wantParam: 40, wantTUI: 40, wantStr: "40"},
		{name: "hexadecimal", arg: "0x10", wantParam: 16, wantTUI: 16, wantStr: "16"},
		{name: "negative_rejected", arg: "-1", wantErrText: ">= 0"},
		{name: "invalid_literal", arg: "notanumber", wantErrText: "invalid syntax"},
		{name: "invalid_octal_literal", arg: "08", wantErrText: "invalid syntax"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, f, _ := newFS()
			err := fs.Parse([]string{"-max-steps", tc.arg})
			if tc.wantErrText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
					t.Fatalf("Parse(%q) err = %v, want substring %q", tc.arg, err, tc.wantErrText)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) unexpected err: %v", tc.arg, err)
			}
			if f.Param() != tc.wantParam || f.TUIFlagValue() != tc.wantTUI || f.String() != tc.wantStr {
				t.Fatalf("Parse(%q) = (param=%d, tui=%d, str=%q), want (%d, %d, %q)",
					tc.arg, f.Param(), f.TUIFlagValue(), f.String(), tc.wantParam, tc.wantTUI, tc.wantStr)
			}
		})
	}
}

func TestMaxStepsCrossSurfaceMapping(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	cases := []struct {
		name        string
		param       int
		cfgVal      *int
		wantAgent   int
		wantLimit   int
		wantLimited bool
	}{
		{name: "omitted_flag_and_nil_config", param: 0, cfgVal: nil, wantAgent: agent.DefaultMaxSteps, wantLimit: agent.DefaultMaxSteps, wantLimited: true},
		{name: "omitted_flag_inherits_positive_config", param: 0, cfgVal: intPtr(25), wantAgent: 25, wantLimit: 25, wantLimited: true},
		{name: "omitted_flag_inherits_zero_unlimited_config", param: 0, cfgVal: intPtr(0), wantAgent: -1, wantLimit: 0, wantLimited: false},
		{name: "explicit_zero_flag_unlimited_overrides_config", param: -1, cfgVal: intPtr(25), wantAgent: -1, wantLimit: 0, wantLimited: false},
		{name: "explicit_positive_flag_overrides_zero_config", param: 16, cfgVal: intPtr(0), wantAgent: 16, wantLimit: 16, wantLimited: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotAgent := resolveMaxSteps(tc.param, tc.cfgVal)
			if gotAgent != tc.wantAgent {
				t.Fatalf("resolveMaxSteps(%d, %v) = %d, want %d", tc.param, tc.cfgVal, gotAgent, tc.wantAgent)
			}
			cfg := &agent.Config{MaxSteps: gotAgent}
			limit, limited := cfg.EffectiveMaxSteps()
			if limit != tc.wantLimit || limited != tc.wantLimited {
				t.Fatalf("EffectiveMaxSteps() = (%d, %v), want (%d, %v)", limit, limited, tc.wantLimit, tc.wantLimited)
			}
		})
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
