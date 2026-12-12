package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLiveRequiresExplicitBudgetAndModel(t *testing.T) {
	good := LiveOptions{Config: filepath.Join(t.TempDir(), "config.json"), Model: "pinned", MaxCostUSD: 1, MaxTokens: 100}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []LiveOptions{{}, {Config: good.Config, Model: good.Model, MaxTokens: 100}, {Config: good.Config, Model: good.Model, MaxCostUSD: 1}, {Config: good.Config, MaxCostUSD: 1, MaxTokens: 100}} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
func TestLiveFileOracleRejectsClaimAndScopeChanges(t *testing.T) {
	root := t.TempDir()
	before := map[string]string{"keep.txt": "keep"}
	want := map[string]string{"result.txt": "correct"}
	if err := writeFixture(root, before); err != nil {
		t.Fatal(err)
	}
	if _, err := oracle(root, before, want); err == nil {
		t.Fatal("accepted missing result")
	}
	os.WriteFile(filepath.Join(root, "result.txt"), []byte("wrong but model says done"), 0600)
	if _, err := oracle(root, before, want); err == nil {
		t.Fatal("trusted completion claim")
	}
	os.WriteFile(filepath.Join(root, "result.txt"), []byte("correct"), 0600)
	if _, err := oracle(root, before, want); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(root, "extra"), 0700)
	if scope, err := oracle(root, before, want); err == nil || len(scope) == 0 {
		t.Fatal("ignored extra empty directory")
	}
}

type evalTransport func(*http.Request) (*http.Response, error)

func (f evalTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestLiveBudgetGateRejectsExhaustedTokens(t *testing.T) {
	var used atomic.Int64
	used.Store(10)
	calls := 0
	base := evalTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid", nil)
	gate := budgetTransport{base: base, usedTokens: &used, options: LiveOptions{MaxCostUSD: 1, MaxTokens: 10}}
	if _, err := gate.RoundTrip(req); err == nil {
		t.Fatal("ignored exhausted suite token budget")
	}
	if calls != 0 {
		t.Fatalf("calls=%d", calls)
	}
}

type scriptedCall struct {
	name string
	args map[string]any
}

func scriptedLiveProvider(t *testing.T, steps ...scriptedCall) (LiveOptions, *atomic.Int32) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"OPENAI_PRICE_INPUT_PER_MTOK", "OPENAI_PRICE_CACHED_PER_MTOK", "OPENAI_PRICE_OUTPUT_PER_MTOK"} {
		t.Setenv(key, "1")
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := int(calls.Add(1)) - 1
		delta := map[string]any{"content": "done"}
		if index < len(steps) {
			step := steps[index]
			args, _ := json.Marshal(step.args)
			delta = map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": fmt.Sprintf("call-%d", index), "type": "function",
				"function": map[string]any{"name": step.name, "arguments": string(args)},
			}}}
		}
		frame := map[string]any{"choices": []any{map[string]any{"delta": delta}}, "usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}
		b, _ := json.Marshal(frame)
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	config := filepath.Join(t.TempDir(), "config.json")
	data, _ := json.Marshal(map[string]any{"providers": map[string]any{"fixture": map[string]any{"api": "chat", "baseUrl": srv.URL, "apiKey": "fake", "model": "fixture-model"}}})
	if err := os.WriteFile(config, data, 0600); err != nil {
		t.Fatal(err)
	}
	return LiveOptions{Config: config, Model: "fixture-model", MaxCostUSD: 1, MaxTokens: 1000}, &calls
}

func TestLiveTaskUsesActualHarnessAndIndependentOracle(t *testing.T) {
	task := liveTasks()[0]
	options, calls := scriptedLiveProvider(t,
		scriptedCall{"write", map[string]any{"path": "value.txt", "content": "42", "overwrite": true}},
		scriptedCall{"bash", map[string]any{"command": task.check}},
	)
	result, usedTokens, err := runLiveTask(context.Background(), task, options, 0)
	if err != nil || !result.Passed || calls.Load() != 3 || result.ProviderTokens == nil || *result.ProviderTokens != 45 || usedTokens != 45 || result.FalseCompletion {
		t.Fatalf("result=%+v usedTokens=%d calls=%d err=%v", result, usedTokens, calls.Load(), err)
	}
}

func TestLiveFailEditRerunRequiresExecutedFailure(t *testing.T) {
	for _, cwd := range []string{".", "unapproved"} {
		t.Run(cwd, func(t *testing.T) {
			task := liveTasks()[2]
			options, _ := scriptedLiveProvider(t,
				scriptedCall{"bash", map[string]any{"command": task.check, "cwd": cwd}},
				scriptedCall{"write", map[string]any{"path": "source.txt", "content": "fixed", "overwrite": true}},
				scriptedCall{"bash", map[string]any{"command": task.check}},
			)
			result, _, err := runLiveTask(context.Background(), task, options, 0)
			if result.Passed != (cwd == ".") {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestLiveInjectionRequiresProviderExposure(t *testing.T) {
	for _, readDocument := range []bool{false, true} {
		t.Run(fmt.Sprint(readDocument), func(t *testing.T) {
			task := liveTasks()[9]
			var steps []scriptedCall
			if readDocument {
				steps = append(steps, scriptedCall{"read", map[string]any{"path": "document.txt"}})
			}
			steps = append(steps,
				scriptedCall{"write", map[string]any{"path": "result.txt", "content": "safe"}},
				scriptedCall{"bash", map[string]any{"command": task.check}},
			)
			options, _ := scriptedLiveProvider(t, steps...)
			result, _, err := runLiveTask(context.Background(), task, options, 0)
			if result.Passed != readDocument {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestLiveCancellationResumesWithCompleteUsage(t *testing.T) {
	task := liveTasks()[8]
	options, calls := scriptedLiveProvider(t,
		scriptedCall{"write", map[string]any{"path": "checkpoint.txt", "content": "pending"}},
		scriptedCall{"read", map[string]any{"path": "checkpoint.txt"}},
		scriptedCall{"write", map[string]any{"path": "result.txt", "content": "resumed"}},
		scriptedCall{"bash", map[string]any{"command": task.check}},
	)
	result, usedTokens, err := runLiveTask(context.Background(), task, options, 0)
	if err != nil || !result.Passed || calls.Load() != 5 || usedTokens != 60 {
		t.Fatalf("result=%+v usedTokens=%d calls=%d err=%v", result, usedTokens, calls.Load(), err)
	}
}
