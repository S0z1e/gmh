package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPrintStepLimitProcessHelper(t *testing.T) {
	if os.Getenv("NOOK_STEP_LIMIT_HELPER") != "1" {
		return
	}
	os.Args = append([]string{"nookcode"}, strings.Split(os.Getenv("NOOK_STEP_LIMIT_ARGS"), "|")...)
	main()
}

func runCLIStepLimitHelper(t *testing.T, args []string) (string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(exe, "-test.run=^TestPrintStepLimitProcessHelper$")
	c.Env = append(os.Environ(),
		"NOOK_STEP_LIMIT_HELPER=1",
		"NOOK_STEP_LIMIT_ARGS="+strings.Join(args, "|"),
		"HOME="+t.TempDir(),
	)
	out, err := c.CombinedOutput()
	return string(out), err
}

func startCLIFreshStepServer(t *testing.T, toolSteps int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Tools    []json.RawMessage `json:"tools"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		n := int(calls.Add(1))
		w.Header().Set("Content-Type", "text/event-stream")
		isGrace := len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "user" &&
			strings.Contains(req.Messages[len(req.Messages)-1].Content, "Do not call any more tools")
		if len(req.Tools) > 0 && !isGrace && n <= toolSteps {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"w.txt\\\",\\\"offset\\\":%d}\"}}]}}]}\n\n", n, n)
			fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"cli-done\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3,\"total_tokens\":23}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func writeCLITestConfig(t *testing.T, url string) (root, cfgPath string) {
	t.Helper()
	root = t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "w.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(root, "provider.json")
	data, err := json.Marshal(map[string]any{
		"defaultProvider": "mock",
		"defaultModel":    "m",
		"providers": map[string]any{
			"mock": map[string]any{
				"api":     "chat",
				"baseUrl": url,
				"apiKey":  "fake",
				"models":  []map[string]any{{"id": "m"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return root, cfgPath
}

func TestCLIStepLimitFlagsSurfacingAndPrintExecution(t *testing.T) {
	t.Run("default_50_surfaced_and_enforced", func(t *testing.T) {
		srv, calls := startCLIFreshStepServer(t, 60)
		root, cfgPath := writeCLITestConfig(t, srv.URL)
		out, err := runCLIStepLimitHelper(t, []string{"-p", "keep reading", "-mode", "auto", "-root", root, "-config", cfgPath})
		if err == nil {
			t.Fatalf("expected nonzero exit when default 50-step cap hits, out=%s", out)
		}
		if !strings.Contains(out, "max-steps=50") || !strings.Contains(out, "step cap reached (50)") || !strings.Contains(out, "cli-done") {
			t.Fatalf("unexpected output: %s", out)
		}
		if got := calls.Load(); got != 51 {
			t.Fatalf("calls = %d, want 51 (50 steps + 1 grace call)", got)
		}
	})

	t.Run("positive_override_surfaced_and_enforced", func(t *testing.T) {
		srv, calls := startCLIFreshStepServer(t, 10)
		root, cfgPath := writeCLITestConfig(t, srv.URL)
		out, err := runCLIStepLimitHelper(t, []string{"-p", "cap at 3", "-mode", "auto", "-max-steps", "3", "-root", root, "-config", cfgPath})
		if err == nil {
			t.Fatalf("expected nonzero exit at step cap 3, out=%s", out)
		}
		if !strings.Contains(out, "max-steps=3") || !strings.Contains(out, "step cap reached (3)") {
			t.Fatalf("unexpected output: %s", out)
		}
		if got := calls.Load(); got != 4 {
			t.Fatalf("calls = %d, want 4", got)
		}
	})

	t.Run("zero_unlimited_runs_past_default", func(t *testing.T) {
		srv, calls := startCLIFreshStepServer(t, 55)
		root, cfgPath := writeCLITestConfig(t, srv.URL)
		out, err := runCLIStepLimitHelper(t, []string{"-p", "finish in 55", "-mode", "auto", "-max-steps", "0", "-root", root, "-config", cfgPath})
		if err != nil {
			t.Fatalf("unexpected error with -max-steps 0: %v\n%s", err, out)
		}
		if !strings.Contains(out, "max-steps=unlimited") || !strings.Contains(out, "cli-done") {
			t.Fatalf("unexpected output: %s", out)
		}
		if got := calls.Load(); got != 56 {
			t.Fatalf("calls = %d, want 56", got)
		}
	})

	t.Run("negative_flag_rejected", func(t *testing.T) {
		srv, _ := startCLIFreshStepServer(t, 1)
		root, cfgPath := writeCLITestConfig(t, srv.URL)
		out, err := runCLIStepLimitHelper(t, []string{"-p", "nope", "-max-steps", "-1", "-root", root, "-config", cfgPath})
		if err == nil || !strings.Contains(out, "-max-steps") || !strings.Contains(out, ">= 0") {
			t.Fatalf("expected negative -max-steps rejection, err=%v out=%s", err, out)
		}
	})
}
