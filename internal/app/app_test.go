package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"nook/internal/agent"
	"nook/internal/llm"
	"nook/internal/session"
	"nook/internal/tools"
)

func mockServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi there\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

func TestSetupResolvesConfigFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	cfg := `{
		"defaultProvider": "discovery",
		"providers": {
			"openconsole": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "https://www.openconsole.cn/v1", "api": "chat", "model": "deepseek-v4.1-flash"},
			"discovery": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "https://discovery-api.intern-ai.org.cn/v1", "api": "anthropic", "model": "Agents-A1"}
		},
		"mode": "auto",
		"contextLimit": 12345,
		"tuiTheme": "terminal"
	}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if a.Cfg.Client.BaseURL != "https://discovery-api.intern-ai.org.cn/v1" {
		t.Fatalf("baseURL = %q", a.Cfg.Client.BaseURL)
	}
	if a.Cfg.Client.Model != "Agents-A1" || a.Cfg.Client.API != "anthropic" {
		t.Fatalf("client = api %q model %q", a.Cfg.Client.API, a.Cfg.Client.Model)
	}
	if a.Cfg.ProviderName != "discovery" {
		t.Fatalf("provider key = %q", a.Cfg.ProviderName)
	}
	if a.Cfg.Mode != "auto" {
		t.Fatalf("mode = %q", a.Cfg.Mode)
	}
	if a.ContextLimit != 12345 {
		t.Fatalf("contextLimit = %d", a.ContextLimit)
	}
	if a.TUITheme != "terminal" {
		t.Fatalf("tuiTheme = %q", a.TUITheme)
	}
	// -provider picks another entry; env still wins over the file.
	a2, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5, Provider: "openconsole"})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Store.Close()
	if a2.Cfg.Client.Model != "deepseek-v4.1-flash" || a2.Cfg.Client.API != "chat" {
		t.Fatalf("provider openconsole = api %q model %q", a2.Cfg.Client.API, a2.Cfg.Client.Model)
	}
	if a2.Cfg.ProviderName != "openconsole" {
		t.Fatalf("provider key = %q", a2.Cfg.ProviderName)
	}
	t.Setenv("OPENAI_MODEL", "env-model")
	a3, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a3.Store.Close()
	if a3.Cfg.Client.Model != "env-model" {
		t.Fatalf("env should win over config, model = %q", a3.Cfg.Client.Model)
	}
	// Unknown provider is a setup error.
	if _, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5, Provider: "ghost"}); err == nil {
		t.Fatal("unknown provider should fail setup")
	}
}

func TestSetupAndSwitchResolveAPIKeyForms(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "fallback-key")
	t.Setenv("NOOK_TEST_PROVIDER_KEY", "env-key")
	auth := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth <- r.Header.Get("Authorization")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	for _, value := range []string{"literal-key", "$NOOK_TEST_PROVIDER_KEY", "${NOOK_TEST_PROVIDER_KEY}"} {
		t.Run(value, func(t *testing.T) {
			root := t.TempDir()
			raw, err := json.Marshal(map[string]any{"providers": map[string]any{
				"test":  map[string]any{"baseUrl": srv.URL, "apiKey": value, "model": "test"},
				"other": map[string]any{"baseUrl": srv.URL, "apiKey": "switch-key", "model": "other"},
			}, "defaultProvider": "test"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".nook.json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 1})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Store.Close()
			if _, _, err := a.Cfg.Client.Chat(context.Background(), []llm.Message{{Role: "user", Content: "OK"}}, nil, nil); err != nil {
				t.Fatal(err)
			}
			want := "Bearer env-key"
			if value == "literal-key" {
				want = "Bearer literal-key"
			}
			if <-auth != want {
				t.Fatal("provider credential did not reach the authorization header")
			}
			if _, _, _, err := a.SwitchModel("other", "other"); err != nil {
				t.Fatal(err)
			}
			if a.Cfg.Client.APIKey != "switch-key" {
				t.Fatal("model switch did not resolve the literal credential")
			}
		})
	}
}

// The models array: per-model api/contextWindow/maxTokens,
// apiKey "$NAME" resolution, headers, and the defaults when a
// model omits a value.
func TestSetupResolvesModelsArray(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "fallback-key")
	t.Setenv("DISC_TEST_KEY", "disc-key")
	t.Setenv("MODEL_HDR", "model-hdr")
	root := t.TempDir()
	cfg := `{
		"defaultProvider": "discovery",
		"defaultModel": "Agents-A1",
		"providers": {
			"discovery": {
				"baseUrl": "https://discovery-api.intern-ai.org.cn/v1",
				"api": "anthropic-messages",
				"apiKey": "$DISC_TEST_KEY",
				"headers": {"X-Prov": "d1"},
				"models": [
					{"id": "Agents-A1", "reasoning": true, "effort": "high", "contextWindow": 1000000, "maxTokens": 16384, "samplingParams": {"temperature": 0.7}, "headers": {"X-Model": "$MODEL_HDR"}},
					{"id": "deepseek-v4-flash-0731", "api": "openai-completions", "contextWindow": 256000, "maxTokens": 8192}
				]
			},
			"openconsole": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "https://www.openconsole.cn/v1", "api": "chat", "model": "deepseek-v4.1-flash"}
		}
	}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	// Default: the defaultModel entry, with the spelling normalised.
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	c := a.Cfg.Client
	if c.BaseURL != "https://discovery-api.intern-ai.org.cn/v1" || c.Model != "Agents-A1" || c.API != "anthropic" {
		t.Fatalf("client = base %q api %q model %q", c.BaseURL, c.API, c.Model)
	}
	if c.APIKey != "disc-key" {
		t.Fatalf("apiKey = %q, want the $DISC_TEST_KEY value", c.APIKey)
	}
	if a.ContextLimit != 1000000 {
		t.Fatalf("contextLimit = %d, want the model contextWindow", a.ContextLimit)
	}
	if c.MaxTokens != 16384 {
		t.Fatalf("maxTokens = %d, want 16384", c.MaxTokens)
	}
	if c.Headers["X-Prov"] != "d1" || c.Headers["X-Model"] != "model-hdr" {
		t.Fatalf("headers = %v", c.Headers)
	}
	if c.SamplingParams["temperature"] != 0.7 {
		t.Fatalf("samplingParams = %v", c.SamplingParams)
	}
	if c.Effort != "high" || a.Model.Effort != "high" {
		t.Fatalf("effort = client %q model %q, want high", c.Effort, a.Model.Effort)
	}
	if !a.Model.Reasoning || len(a.Model.Input) != 1 || a.Model.Input[0] != "text" {
		t.Fatalf("resolved model = %+v", a.Model)
	}
	// Second model on the same provider overrides the api.
	a2, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5, Model: "deepseek-v4-flash-0731"})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Store.Close()
	if a2.Cfg.Client.API != "chat" || a2.ContextLimit != 256000 || a2.Cfg.Client.MaxTokens != 8192 {
		t.Fatalf("second model: api %q contextLimit %d maxTokens %d", a2.Cfg.Client.API, a2.ContextLimit, a2.Cfg.Client.MaxTokens)
	}
	// A project provider explicitly references OPENAI_API_KEY,
	// and a model that omits limits gets the defaults.
	a3, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5, Provider: "openconsole"})
	if err != nil {
		t.Fatal(err)
	}
	defer a3.Store.Close()
	if a3.Cfg.Client.APIKey != "fallback-key" || a3.Cfg.Client.Model != "deepseek-v4.1-flash" {
		t.Fatalf("openconsole: key %q model %q", a3.Cfg.Client.APIKey, a3.Cfg.Client.Model)
	}
	if a3.ContextLimit != 128000 || a3.Cfg.Client.MaxTokens != 16384 {
		t.Fatalf("defaults: contextLimit %d maxTokens %d", a3.ContextLimit, a3.Cfg.Client.MaxTokens)
	}
	// Unknown model id on a provider with a list is a setup error.
	if _, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5, Model: "ghost"}); err == nil {
		t.Fatal("unknown model should fail setup")
	}
	// No config at all is a setup error now: providers must be
	// configured by the user, there is no built-in default.
	empty := t.TempDir()
	if _, err := Setup(Params{WorkspaceTrust: "trust", Root: empty, MaxSteps: 5}); err == nil || !strings.Contains(err.Error(), "no providers configured") {
		t.Fatalf("no-config setup err = %v, want no-providers-configured", err)
	}
}

// writeMockProvider gives a test root a configured provider, now that
// Setup requires one. OPENAI_BASE_URL still wins for the actual calls.
func writeMockProvider(t *testing.T, root string) {
	t.Helper()
	cfg := `{"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "http://127.0.0.1:1", "api": "chat", "model": "mock"}}}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerHandleTaskAndUsage(t *testing.T) {
	srv := mockServer(t)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	writeMockProvider(t, root)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	var events []agent.Event
	a.Cfg.OnEvent = func(e agent.Event) { events = append(events, e) }
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	if quit := r.Handle(context.Background(), "say hi"); quit {
		t.Fatal("task should not quit")
	}
	if len(a.History) != 3 { // task + context snapshot + assistant
		t.Fatalf("history = %d messages, want 3", len(a.History))
	}
	if r.SessionUsage.TotalTokens != 15 {
		t.Fatalf("session usage total = %d, want 15", r.SessionUsage.TotalTokens)
	}
	joined := strings.Join(printed, "\n")
	if !strings.Contains(joined, "[usage] turn: prompt=10") {
		t.Fatalf("turn usage not printed: %v", printed)
	}
	if quit := r.Handle(context.Background(), "/usage"); quit {
		t.Fatal("/usage should not quit")
	}
	if !strings.Contains(strings.Join(printed, "\n"), "[usage] session: prompt=10") {
		t.Fatalf("session usage not printed: %v", printed)
	}
}

func TestRunnerHandleClear(t *testing.T) {
	srv := mockServer(t)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	writeMockProvider(t, root)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	r := &Runner{App: a, Print: func(format string, args ...any) {}}
	r.Handle(context.Background(), "say hi")
	if len(a.History) == 0 {
		t.Fatal("history should have messages before clear")
	}
	if quit := r.Handle(context.Background(), "/clear"); quit {
		t.Fatal("/clear should not quit")
	}
	if len(a.History) != 0 {
		t.Fatalf("history after /clear = %d, want 0", len(a.History))
	}
}

// A plain word in the task does not load skill content. The explicit
// slash command still loads the user-selected skill.
func TestRunnerLoadsSkillOnExplicitRequest(t *testing.T) {
	srv := mockServer(t)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	writeMockProvider(t, root)
	skillDir := filepath.Join(root, ".agents", "skills", "greeter")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: greeter\ndescription: Greets people.\n---\n# Greeter\nSay hello warmly.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if len(a.Skills) != 1 || a.Skills[0].Name != "greeter" {
		t.Fatalf("skills = %v, want [greeter]", a.Skills)
	}
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	r.Handle(context.Background(), "Who greets the greeter at the door?")
	if r.LastErr != nil {
		t.Fatal(r.LastErr)
	}
	for _, m := range a.History {
		if m.Kind == "skill" || strings.Contains(m.Content, "Say hello warmly.") {
			t.Fatalf("implicit skill injection: %+v", m)
		}
	}
	r.Handle(context.Background(), "/skill:greeter")
	skill := a.History[len(a.History)-1]
	if skill.Kind != "skill" || !strings.Contains(skill.Content, "Say hello warmly.") {
		t.Fatalf("explicit command did not load the skill: %+v", skill)
	}
	if !strings.Contains(strings.Join(printed, "\n"), "Loaded skill greeter") {
		t.Fatalf("no explicit-load notice printed: %v", printed)
	}
}

// Session token usage accumulates across turns.
func TestRunnerSessionUsageAccumulates(t *testing.T) {
	srv := mockServer(t)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	writeMockProvider(t, root)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	r.Handle(context.Background(), "say hi")
	if r.SessionUsage.TotalTokens != 15 {
		t.Fatalf("session tokens = %d, want 15", r.SessionUsage.TotalTokens)
	}
	r.Handle(context.Background(), "say hi again")
	if r.SessionUsage.TotalTokens != 30 {
		t.Fatalf("session tokens after 2 turns = %d, want 30", r.SessionUsage.TotalTokens)
	}
}

// /jobs lists background jobs: none, then running, then done with exit code.
func TestRunnerJobsCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	writeMockProvider(t, root)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	if quit := r.Handle(context.Background(), "/jobs"); quit {
		t.Fatal("/jobs should not quit")
	}
	if !strings.Contains(strings.Join(printed, "\n"), "No background jobs.") {
		t.Fatalf("/jobs with no jobs printed: %v", printed)
	}
	job, err := a.Cfg.Exec.BashBackground(context.Background(), tools.BashArgs{Command: "sleep 2; echo done"})
	if err != nil {
		t.Fatal(err)
	}
	printed = nil
	if quit := r.Handle(context.Background(), "/jobs"); quit {
		t.Fatal("/jobs should not quit")
	}
	joined := strings.Join(printed, "\n")
	if !strings.Contains(joined, "bg-1") || !strings.Contains(joined, "running") || !strings.Contains(joined, "sleep 2") {
		t.Fatalf("/jobs should list the running job: %v", printed)
	}
	<-job.Done()
	printed = nil
	if quit := r.Handle(context.Background(), "/jobs"); quit {
		t.Fatal("/jobs should not quit")
	}
	joined = strings.Join(printed, "\n")
	if !strings.Contains(joined, "bg-1") || !strings.Contains(joined, "done") || !strings.Contains(joined, "exit 0") {
		t.Fatalf("/jobs should list the finished job with exit 0: %v", printed)
	}
}

func TestRunnerHandleQuit(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	writeMockProvider(t, root)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	r := &Runner{App: a, Print: func(format string, args ...any) {}}
	if !r.Handle(context.Background(), "/quit") {
		t.Fatal("/quit should return true")
	}
	if r.Handle(context.Background(), "hello") {
		t.Fatal("a task should not quit")
	}
}

// writeTestPNG writes a tiny valid PNG to root.
func writeTestPNG(t *testing.T, root, name string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Images: -image loads at Setup, /image queues for the next turn and
// rides on the task message, and a bad path fails Setup.
func TestImageAttachAndSend(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi there\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	cfg := `{"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "http://127.0.0.1:1", "api": "chat", "models": [{"id": "mock", "input": ["text", "image"]}]}}}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestPNG(t, root, "pic.png")

	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5, Images: []string{"pic.png"}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if len(a.PendingImages) != 1 || a.PendingImages[0].MediaType != "image/png" {
		t.Fatalf("pending = %+v", a.PendingImages)
	}
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	if quit := r.Handle(context.Background(), "describe the image"); quit {
		t.Fatal("task should not quit")
	}
	if len(a.PendingImages) != 0 {
		t.Fatal("pending images should clear after the turn")
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], "image_url") || !strings.Contains(bodies[0], "data:image/png;base64,") {
		t.Fatalf("request body has no image part: %v", bodies)
	}
	// /image queues for the next turn.
	if quit := r.Handle(context.Background(), "/image pic.png"); quit {
		t.Fatal("/image should not quit")
	}
	if len(a.PendingImages) != 1 {
		t.Fatalf("pending after /image = %d, want 1", len(a.PendingImages))
	}
	if !strings.Contains(strings.Join(printed, "\n"), "Attached pic.png") {
		t.Fatalf("no attach confirmation: %v", printed)
	}
	if quit := r.Handle(context.Background(), "again"); quit {
		t.Fatal("task should not quit")
	}
	if len(bodies) != 2 || !strings.Contains(bodies[1], "image_url") {
		t.Fatalf("second request has no image part: %v", bodies)
	}
	// /image with no argument lists pending (none left).
	printed = nil
	r.Handle(context.Background(), "/image")
	if !strings.Contains(strings.Join(printed, "\n"), "No images attached") {
		t.Fatalf("/image with no arg = %v", printed)
	}
	// A bad -image path fails Setup.
	if _, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5, Images: []string{"gone.png"}}); err == nil {
		t.Fatal("missing -image file should fail setup")
	}
}

// A model whose input is text-only refuses images, at Setup and at
// /image, with an error that says what to change.
func TestImageRefusedWithoutInput(t *testing.T) {
	srv := mockServer(t)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	writeMockProvider(t, root)
	writeTestPNG(t, root, "pic.png")

	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	r.Handle(context.Background(), "/image pic.png")
	if len(a.PendingImages) != 0 {
		t.Fatal("refused image must not queue")
	}
	if !strings.Contains(strings.Join(printed, "\n"), "image input is not enabled") {
		t.Fatalf("/image refusal = %v", printed)
	}
	if _, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5, Images: []string{"pic.png"}}); err == nil || !strings.Contains(err.Error(), "image input is not enabled") {
		t.Fatalf("-image setup err = %v, want the image-input hint", err)
	}
}

// Two providers with distinct models, apis and limits, for /model.
func writeSwitchConfig(t *testing.T, root string) {
	t.Helper()
	cfg := `{
		"defaultProvider": "prov-a",
		"defaultModel": "a1",
		"providers": {
			"prov-a": {
				"baseUrl": "http://127.0.0.1:11/v1", "api": "chat", "apiKey": "$KEY_A",
				"models": [
					{"id": "a1", "contextWindow": 1000, "maxTokens": 100, "input": ["text"]},
					{"id": "a2", "api": "anthropic-messages", "contextWindow": 2000, "maxTokens": 200, "input": ["text", "image"]}
				]
			},
			"prov-b": {
				"baseUrl": "http://127.0.0.1:12/v1", "api": "openai-responses", "apiKey": "$KEY_B",
				"models": [{"id": "b1", "contextWindow": 3000, "maxTokens": 300}]
			},
			"prov-nokey": {
				"baseUrl": "http://127.0.0.1:13/v1", "api": "chat", "apiKey": "$KEY_MISSING",
				"models": [{"id": "n1"}]
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KEY_A", "key-a")
	t.Setenv("KEY_B", "key-b")
	root := t.TempDir()
	writeSwitchConfig(t, root)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if a.Model.ID != "a1" || a.Cfg.Client.Provider != "prov-a" || a.Cfg.Client.API != "chat" || a.ContextLimit != 1000 {
		t.Fatalf("initial model = %s/%s limit %d", a.Model.ID, a.Cfg.Client.API, a.ContextLimit)
	}
	// Same provider, different api: the client is rebuilt, the
	// context limit and image-input flag follow the new model.
	prov, model, api, err := a.SwitchModel("", "a2")
	if err != nil {
		t.Fatal(err)
	}
	if prov != "prov-a" || model != "a2" || api != "anthropic" {
		t.Fatalf("switch = %s/%s/%s", prov, model, api)
	}
	if a.Cfg.Client.Model != "a2" || a.Cfg.Client.API != "anthropic" || a.Cfg.Client.MaxTokens != 200 {
		t.Fatalf("client = %+v", a.Cfg.Client)
	}
	if a.ContextLimit != 2000 || !a.Cfg.Exec.ImageInput {
		t.Fatalf("limit = %d, imageInput = %v", a.ContextLimit, a.Cfg.Exec.ImageInput)
	}
	// Another provider by name: base URL and key follow it.
	prov, model, api, err = a.SwitchModel("prov-b", "b1")
	if err != nil {
		t.Fatal(err)
	}
	if prov != "prov-b" || model != "b1" || api != "responses" {
		t.Fatalf("switch = %s/%s/%s", prov, model, api)
	}
	if a.Cfg.Client.Provider != "prov-b" || a.Cfg.Client.BaseURL != "http://127.0.0.1:12/v1" || a.Cfg.Client.APIKey != "key-b" {
		t.Fatalf("client = %+v", a.Cfg.Client)
	}
	if a.ContextLimit != 3000 || a.Cfg.Exec.ImageInput {
		t.Fatalf("limit = %d, imageInput = %v", a.ContextLimit, a.Cfg.Exec.ImageInput)
	}
	// A bare model id finds its provider (current provider does not
	// have it, prov-a does).
	prov, model, api, err = a.SwitchModel("", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if prov != "prov-a" || model != "a1" || api != "chat" {
		t.Fatalf("bare-name switch = %s/%s/%s", prov, model, api)
	}
	// Errors leave the current model untouched.
	if _, _, _, err := a.SwitchModel("", "nope"); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("unknown model err = %v", err)
	}
	if _, _, _, err := a.SwitchModel("nope", "a1"); err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Fatalf("unknown provider err = %v", err)
	}
	if _, _, _, err := a.SwitchModel("prov-nokey", "n1"); err == nil || !strings.Contains(err.Error(), "KEY_MISSING") {
		t.Fatalf("missing key err = %v", err)
	}
	if a.Model.ID != "a1" || a.Provider != "prov-a" {
		t.Fatalf("failed switches moved the model to %s/%s", a.Provider, a.Model.ID)
	}
	// FindModel: current provider first, then the rest.
	if p, ok := a.FindModel("b1"); !ok || p != "prov-b" {
		t.Fatalf("FindModel(b1) = %q %v", p, ok)
	}
	if p, ok := a.FindModel("a2"); !ok || p != "prov-a" {
		t.Fatalf("FindModel(a2) = %q %v", p, ok)
	}
	if _, ok := a.FindModel("nope"); ok {
		t.Fatal("FindModel should fail for an unknown id")
	}
}

// /model lists, switches by provider/model and by bare name, and
// refuses unknown models without moving.
func TestModelCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KEY_A", "key-a")
	t.Setenv("KEY_B", "key-b")
	root := t.TempDir()
	writeSwitchConfig(t, root)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	r.Handle(context.Background(), "/model")
	joined := strings.Join(printed, "\n")
	for _, want := range []string{"* prov-a/a1 (chat)", "prov-a/a2 (anthropic)", "prov-b/b1 (responses)", "Usage: /model"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("/model list = %v, want %q", printed, want)
		}
	}
	printed = nil
	r.Handle(context.Background(), "/model prov-a/a2")
	if a.Model.ID != "a2" || a.Cfg.Client.API != "anthropic" {
		t.Fatalf("after /model, model = %s/%s", a.Model.ID, a.Cfg.Client.API)
	}
	if !strings.Contains(strings.Join(printed, "\n"), "Switched to prov-a/a2 (anthropic)") {
		t.Fatalf("switch confirmation = %v", printed)
	}
	printed = nil
	r.Handle(context.Background(), "/model b1")
	if a.Model.ID != "b1" || a.Provider != "prov-b" {
		t.Fatalf("bare /model b1 = %s/%s", a.Provider, a.Model.ID)
	}
	printed = nil
	r.Handle(context.Background(), "/model nope")
	if a.Model.ID != "b1" {
		t.Fatal("failed /model moved the model")
	}
	if !strings.Contains(strings.Join(printed, "\n"), "[error]") {
		t.Fatalf("bad /model = %v, want an error line", printed)
	}
}

// Setup wires trusted guidance without freezing it in the system prompt.
func TestSetupEnablesProjectGuidance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	writeMockProvider(t, root)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("Project codename: ZEBRA-7.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if strings.Contains(a.Cfg.System, "ZEBRA-7") || !a.Cfg.Exec.GuidanceEnabled() {
		t.Fatalf("guidance is not live: %q", a.Cfg.System)
	}
	snapshot, err := a.Cfg.Exec.Guidance.Resolve(context.Background(), "")
	if err != nil || len(snapshot.Files) != 1 || !strings.Contains(snapshot.Files[0].Prefix, "ZEBRA-7") {
		t.Fatalf("project guidance = %+v; err = %v", snapshot, err)
	}
}

// Setup loads plugins from the project root: the registry lands on
// the app, the plugin tools join the model's tool list, and the
// executor dispatches plugin calls to the JS handler.
func TestSetupLoadsPlugins(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	writeMockProvider(t, root)
	plugDir := filepath.Join(root, ".agents", "plugins", "echo")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "plugin.json"), []byte(`{"name": "echo", "description": "Echo plugin.", "version": "0.1.0", "entry": "echo.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "echo.js"), []byte(`harness.registerTool("echo", "Echo back the message.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);`), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	if a.Plugins == nil || !a.Plugins.Has("echo") {
		t.Fatalf("app plugins = %v, want the echo plugin", a.Plugins)
	}
	found := false
	for _, d := range a.Cfg.Tools {
		if d.Function.Name == "echo" {
			found = true
		}
	}
	if !found {
		t.Fatalf("config tools = %v, want echo", a.Cfg.Tools)
	}
	res, err := a.Cfg.Exec.Dispatch(context.Background(), "echo", `{"msg":"wired"}`)
	if err != nil || res.Text != "echo:wired" {
		t.Fatalf("dispatch echo = %q, %v", res.Text, err)
	}
}

// /plugins lists every discovered plugin with its tools and state:
// loaded, disabled (config), skipped (broken entry) — and a root
// with no plugins says so plainly.
func TestPluginsCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	cfg := `{"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "http://127.0.0.1:1", "api": "chat", "model": "mock"}}, "plugins": {"disabled": ["off"]}}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin := func(name, entry, src string) {
		dir := filepath.Join(root, ".agents", "plugins", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf(`{"name": %q, "description": "%s plugin.", "version": "0.1.0", "entry": %q}`, name, name, entry)
		if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, entry), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePlugin("echo", "echo.js", `harness.registerTool("echo", "Echo back the message.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);`)
	writePlugin("off", "off.js", `harness.registerTool("offtool", "Off.", {type: "object", properties: {}}, () => "off");`)
	writePlugin("boom", "boom.js", `throw new Error("kaboom");`)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	// The disabled plugin's tools never reach the model or dispatch.
	if a.Plugins.Has("offtool") {
		t.Fatal("disabled plugin tool still registered")
	}
	for _, d := range a.Cfg.Tools {
		if d.Function.Name == "offtool" {
			t.Fatal("disabled tool in the model tool list")
		}
	}
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	r.Handle(context.Background(), "/plugins")
	joined := strings.Join(printed, "\n")
	if !strings.Contains(joined, "echo") || !strings.Contains(joined, "echo") || !strings.Contains(joined, "[loaded]") {
		t.Fatalf("/plugins loaded line = %v", printed)
	}
	if !strings.Contains(joined, "off") || !strings.Contains(joined, "[disabled]") {
		t.Fatalf("/plugins disabled line = %v", printed)
	}
	if !strings.Contains(joined, "boom") || !strings.Contains(joined, "[skipped]") || !strings.Contains(joined, "kaboom") {
		t.Fatalf("/plugins skipped line = %v", printed)
	}
	// A root with no plugins says so plainly.
	root2 := t.TempDir()
	writeMockProvider(t, root2)
	a2, err := Setup(Params{WorkspaceTrust: "trust", Root: root2, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Store.Close()
	printed = nil
	r2 := &Runner{App: a2, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	r2.Handle(context.Background(), "/plugins")
	if !strings.Contains(strings.Join(printed, "\n"), "No plugins found in") {
		t.Fatalf("/plugins empty = %v", printed)
	}
}

// /sessions lists, /resume switches, /rename moves (current and other).
func TestSessionsCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	writeMockProvider(t, root)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	current := a.Store.ID

	other, err := session.Open("other", session.OpenOptions{Workspace: a.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Append(llm.Message{Role: "user", Content: "task about beta"}); err != nil {
		t.Fatal(err)
	}
	other.Close()

	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	// List: current marked *, other with its preview.
	r.Handle(context.Background(), "/sessions")
	joined := strings.Join(printed, "\n")
	if !strings.Contains(joined, "* "+current) || !strings.Contains(joined, "other") || !strings.Contains(joined, "task about beta") {
		t.Fatalf("/sessions = %v", printed)
	}
	// Resume the other session: history loads, store id follows.
	printed = nil
	r.Handle(context.Background(), "/resume other")
	if a.Store.ID != "other" {
		t.Fatalf("after /resume, store = %q", a.Store.ID)
	}
	if len(a.History) != 1 || a.History[0].Content != "task about beta" {
		t.Fatalf("after /resume, history = %v", a.History)
	}
	if !strings.Contains(strings.Join(printed, "\n"), "Resumed session other (1 messages)") {
		t.Fatalf("resume confirmation = %v", printed)
	}
	// Rename the (now current) session: the store follows.
	printed = nil
	r.Handle(context.Background(), "/rename other renamed")
	if a.Store.ID != "renamed" {
		t.Fatalf("after /rename current, store = %q", a.Store.ID)
	}
	if !strings.Contains(strings.Join(printed, "\n"), "Renamed session other → renamed.") {
		t.Fatalf("rename confirmation = %v", printed)
	}
	// Rename a session that is not current.
	third, err := session.Open("third", session.OpenOptions{Workspace: a.Root})
	if err != nil {
		t.Fatal(err)
	}
	third.Close()
	printed = nil
	r.Handle(context.Background(), "/rename third third2")
	if _, err := os.Stat(filepath.Join(session.Dir(), "third2.jsonl")); err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}
	// Errors: unknown resume, rename onto an existing id, bad id.
	for _, bad := range []string{"/resume nope", "/rename renamed third2", "/rename renamed bad/id", "/resume", "/rename renamed"} {
		printed = nil
		r.Handle(context.Background(), bad)
		if !strings.Contains(strings.Join(printed, "\n"), "[error]") && !strings.Contains(strings.Join(printed, "\n"), "Usage:") {
			t.Fatalf("%q = %v, want an error or usage line", bad, printed)
		}
	}
	if a.Store.ID != "renamed" {
		t.Fatal("failed commands moved the session")
	}
	// The list now shows the renamed session.
	printed = nil
	r.Handle(context.Background(), "/sessions")
	joined = strings.Join(printed, "\n")
	if !strings.Contains(joined, "* renamed") || strings.Contains(joined, " other ") {
		t.Fatalf("/sessions after rename = %v", printed)
	}
}

// --sandbox: missing bwrap fails Setup; a working bwrap (here a stub
// that exits 0 for the probe) enables it, via flag, env or config.
func TestSetupSandbox(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	writeMockProvider(t, root)

	sandboxBin := "bwrap"
	if runtime.GOOS == "darwin" {
		sandboxBin = "sandbox-exec"
	}

	// (a) No sandbox binary on PATH: Setup fails fast.
	emptyDir := t.TempDir()
	t.Setenv("PATH", emptyDir)
	if _, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5, Sandbox: true}); err == nil || !strings.Contains(err.Error(), sandboxBin) {
		t.Fatalf("sandbox without %s err = %v", sandboxBin, err)
	}

	// (b) A sandbox stub on PATH: flag enables the sandbox.
	binDir := t.TempDir()
	stub := filepath.Join(binDir, sandboxBin)
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5, Sandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.Exec.Sandbox || a.Cfg.Exec.BwrapPath != stub {
		t.Fatalf("sandbox not enabled: %+v", a.Cfg.Exec)
	}
	a.Store.Close()

	// (c) Config sandbox:true enables it without the flag.
	cfg := `{"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "http://127.0.0.1:1", "api": "chat", "model": "mock"}}, "sandbox": true}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err = Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.Exec.Sandbox {
		t.Fatal("config sandbox:true did not enable the sandbox")
	}
	a.Store.Close()

	// (d) Env NOOK_SANDBOX=1 enables it too.
	cfg = `{"providers": {"mock": {"apiKey": "$OPENAI_API_KEY", "baseUrl": "http://127.0.0.1:1", "api": "chat", "model": "mock"}}}`
	if err := os.WriteFile(filepath.Join(root, ".nook.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOOK_SANDBOX", "1")
	a, err = Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !a.Cfg.Exec.Sandbox {
		t.Fatal("NOOK_SANDBOX=1 did not enable the sandbox")
	}
	a.Store.Close()
}

// Phase 4: lifecycle hooks.

// recordingServer is mockServer that also captures every request
// body, so a test can see exactly what the model was sent.
func recordingServer(t *testing.T, bodies *[][]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi there\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

func writePhase4Plugin(t *testing.T, root, name, src string) {
	t.Helper()
	dir := filepath.Join(root, ".agents", "plugins", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"name": %q, "description": "%s plugin.", "version": "0.1.0", "entry": "note.js"}`, name, name)
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.js"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A turn runs the before_agent_start and context hooks: the model
// sees the persisted turn snapshot and a transient context rewrite.
func TestRunnerTurnRunsPhase4Hooks(t *testing.T) {
	var bodies [][]byte
	srv := recordingServer(t, &bodies)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	writeMockProvider(t, root)
	writePhase4Plugin(t, root, "note", `
harness.on("before_agent_start", () => "Remember: the vault is 7-3-9.");
harness.on("context", (e) => {
  const msgs = e.messages.slice();
  msgs.push({role: "user", content: "Note: use metric units."});
  return msgs;
});
`)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	r := &Runner{App: a, Print: func(format string, args ...any) {}}
	if quit := r.Handle(context.Background(), "say hi"); quit {
		t.Fatal("task should not quit")
	}
	if len(bodies) != 1 {
		t.Fatalf("requests = %d, want 1", len(bodies))
	}
	var req struct {
		Messages []llm.Message `json:"messages"`
	}
	if err := json.Unmarshal(bodies[0], &req); err != nil {
		t.Fatalf("request body not JSON: %v", err)
	}
	// The system prefix stays static; the hook contribution is appended
	// after the current task and transient context rewrite.
	if len(req.Messages) < 3 || req.Messages[0].Role != "system" {
		t.Fatalf("request messages = %+v", req.Messages)
	}
	snapshot := req.Messages[len(req.Messages)-1]
	if snapshot.Role != "user" || !strings.Contains(snapshot.Content, "[plugin note] Remember: the vault is 7-3-9.") {
		t.Fatalf("contribution message = %+v, want an appended turn snapshot", snapshot)
	}
	foundRewrite, foundTask := false, false
	for _, m := range req.Messages {
		if m.Role == "user" && m.Content == "Note: use metric units." {
			foundRewrite = true
		}
		if m.Role == "user" && m.Content == "say hi" {
			foundTask = true
		}
	}
	if !foundRewrite || !foundTask {
		t.Fatalf("request messages = %+v, want the context rewrite and the task", req.Messages)
	}
	// The snapshot persists; the explicit context rewrite stays transient.
	if len(a.History) != 3 || a.History[1].Kind != "turn_context" {
		t.Fatalf("history = %d messages, want task + snapshot + assistant", len(a.History))
	}
	data, err := os.ReadFile(a.Store.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "7-3-9") || strings.Contains(string(data), "metric units") {
		t.Fatalf("session file contains hook text:\n%s", data)
	}
}

// session_start fires when a session becomes current (NewSession,
// LoadSession), session_switch fires when the id changes, and
// neither fires at Setup or on ResetSession.
func TestSessionEventsFireOnNewAndLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	writeMockProvider(t, root)
	writePhase4Plugin(t, root, "watcher", `
harness.on("session_start", (e) => { harness.writeFile("start-" + e.session + ".txt", "started"); });
harness.on("session_switch", (e) => { harness.writeFile("switch-" + e.previous + "-to-" + e.session + ".txt", "switched"); });
`)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	dataDir := filepath.Join(root, ".agents", "plugins", "watcher", "data")
	countFiles := func() int {
		entries, _ := os.ReadDir(dataDir)
		return len(entries)
	}
	// The initial session at Setup fires nothing: plugins were not
	// loaded yet when it was created.
	if n := countFiles(); n != 0 {
		t.Fatalf("Setup fired session events: %d files", n)
	}
	firstID := a.Store.ID
	store, err := a.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "start-"+store.ID+".txt")); err != nil {
		t.Fatalf("NewSession did not fire session_start: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "switch-"+firstID+"-to-"+store.ID+".txt")); err != nil {
		t.Fatalf("NewSession did not fire session_switch: %v", err)
	}
	secondID := store.ID
	if _, err := a.LoadSession(firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "start-"+firstID+".txt")); err != nil {
		t.Fatalf("LoadSession did not fire session_start: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "switch-"+secondID+"-to-"+firstID+".txt")); err != nil {
		t.Fatalf("LoadSession did not fire session_switch: %v", err)
	}
	// Loading the same session again fires start, but not switch
	// (old id == new id): no switch file for the id to itself.
	if _, err := a.LoadSession(firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "switch-"+firstID+"-to-"+firstID+".txt")); !os.IsNotExist(err) {
		t.Fatal("same-session load fired session_switch")
	}
	// ResetSession fires neither event.
	r := &Runner{App: a, Print: func(format string, args ...any) {}}
	before := countFiles()
	if _, err := r.ResetSession(); err != nil {
		t.Fatal(err)
	}
	if n := countFiles(); n != before {
		t.Fatalf("ResetSession wrote %d files, want none", n-before)
	}
}

// /compact runs the session_before_compact hooks: their instructions
// land in the summary prompt after section 6, and a throwing hook
// does not break the compact.
func TestDoCompactRunsSessionBeforeCompactHooks(t *testing.T) {
	var bodies [][]byte
	srv := recordingServer(t, &bodies)
	defer srv.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	root := t.TempDir()
	writeMockProvider(t, root)
	writePhase4Plugin(t, root, "keeper", `harness.on("session_before_compact", () => "Keep the plan: ship it.");`)
	writePhase4Plugin(t, root, "boom", `harness.on("session_before_compact", () => { throw new Error("kaboom"); });`)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	var printed []string
	r := &Runner{App: a, Print: func(format string, args ...any) {
		printed = append(printed, fmt.Sprintf(format, args...))
	}}
	r.Handle(context.Background(), "say hi")
	if quit := r.Handle(context.Background(), "/compact"); quit {
		t.Fatal("/compact should not quit")
	}
	if len(bodies) != 2 {
		t.Fatalf("requests = %d, want 2 (turn + compact)", len(bodies))
	}
	var turnReq, req struct {
		Messages []llm.Message `json:"messages"`
	}
	if err := json.Unmarshal(bodies[0], &turnReq); err != nil {
		t.Fatalf("turn request body not JSON: %v", err)
	}
	if err := json.Unmarshal(bodies[1], &req); err != nil {
		t.Fatalf("compact request body not JSON: %v", err)
	}
	if len(req.Messages) <= len(turnReq.Messages) {
		t.Fatalf("compact request did not reuse live prefix: turn=%d compact=%d", len(turnReq.Messages), len(req.Messages))
	}
	for i := range turnReq.Messages {
		if req.Messages[i].Role != turnReq.Messages[i].Role || req.Messages[i].Content != turnReq.Messages[i].Content {
			t.Fatalf("compact request mutated prefix message %d:\nwant: %+v\ngot:  %+v", i, turnReq.Messages[i], req.Messages[i])
		}
	}
	prompt := req.Messages[len(req.Messages)-1].Content
	sec6 := strings.Index(prompt, "6. Next steps")
	extra := strings.Index(prompt, "[plugin keeper] Keep the plan: ship it.")
	if sec6 < 0 || extra < 0 || !(sec6 < extra) {
		t.Fatalf("compact prompt missing or misplaced the plugin instruction:\n%s", prompt)
	}
	if !strings.Contains(strings.Join(printed, "\n"), "[compact]") {
		t.Fatalf("compact did not print its summary line: %v", printed)
	}
	if len(a.History) != 3 || a.History[0].Kind != "task" || a.History[1].Kind != "summary" || !strings.Contains(a.History[1].Content, "hi there") || a.History[2].Kind != "checkpoint" {
		t.Fatalf("history after compact = %+v, want the active task, summary and source facts", a.History)
	}
}

func TestRunnerUsesCurrentGuidanceAfterExplicitRebind(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	setupRoot := func(marker string) string {
		t.Helper()
		root := t.TempDir()
		writeMockProvider(t, root)
		if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(marker), 0600); err != nil {
			t.Fatal(err)
		}
		return root
	}
	first := setupRoot("previous-workspace-guidance-marker")
	second := setupRoot("current-workspace-guidance-marker")
	writePhase4Plugin(t, second, "rewrite", `
harness.on("context", (e) => {
  const messages = e.messages.map((m) => ({role: m.role, content: m.content}));
  messages.push({role: "user", content: "rebind-context-hook-ran"});
  return messages;
});
`)
	original, err := Setup(Params{Root: first, WorkspaceTrust: "trust"})
	if err != nil {
		t.Fatal(err)
	}
	defer original.Store.Close()
	print := func(string, ...any) {}
	r := &Runner{App: original, Print: print}
	r.Handle(context.Background(), "start the earlier task")
	if r.LastErr != nil || len(requests) != 1 || !strings.Contains(requests[0], "previous-workspace-guidance-marker") {
		t.Fatalf("trusted original workspace lacked live guidance: calls=%d err=%v", len(requests), r.LastErr)
	}
	if err := original.Store.Close(); err != nil {
		t.Fatal(err)
	}
	rebound, err := Setup(Params{Root: second, WorkspaceTrust: "trust", Resume: original.Store.ID, RebindSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rebound.Store.Close()
	r = &Runner{App: rebound, Print: print}
	r.Handle(context.Background(), "continue in the new workspace")
	if r.LastErr != nil || len(requests) != 2 {
		t.Fatalf("rebound turn failed: calls=%d err=%v", len(requests), r.LastErr)
	}
	if strings.Contains(requests[1], "previous-workspace-guidance-marker") || !strings.Contains(requests[1], "current-workspace-guidance-marker") || !strings.Contains(requests[1], "start the earlier task") || !strings.Contains(requests[1], "rebind-context-hook-ran") {
		t.Fatal("rebound prompt did not retain task history with only the new workspace guidance")
	}
}

func TestSetupAndSwitchModelPromptCacheConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("OPENAI_MODEL", "")
	t.Setenv("OPENAI_API_MODE", "")

	// Part 1: File -> Provider -> Model inheritance and explicit false override
	// across Setup and SwitchModel.
	root1 := t.TempDir()
	cfg1 := `{
		"defaultProvider": "anthropic",
		"defaultModel": "claude-inherit",
		"promptCacheRetention": "24h",
		"disablePromptCache": true,
		"providers": {
			"anthropic": {
				"baseUrl": "https://api.example.com/v1",
				"api": "anthropic-messages",
				"apiKey": "$OPENAI_API_KEY",
				"promptCacheRetention": "1h",
				"disablePromptCache": true,
				"models": [
					{"id": "claude-inherit"},
					{"id": "claude-enabled", "disablePromptCache": false},
					{"id": "claude-5m", "promptCacheRetention": "5m", "disablePromptCache": false}
				]
			},
			"openai": {
				"baseUrl": "https://api.example.com/v1",
				"api": "openai-responses",
				"apiKey": "$OPENAI_API_KEY",
				"models": [
					{"id": "gpt-from-file"},
					{"id": "gpt-mem", "promptCacheRetention": "in_memory", "disablePromptCache": false}
				]
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(root1, ".nook.json"), []byte(cfg1), 0o600); err != nil {
		t.Fatal(err)
	}
	a1, err := Setup(Params{WorkspaceTrust: "trust", Root: root1, MaxSteps: 5})
	if err != nil {
		t.Fatalf("Setup(root1): %v", err)
	}
	defer a1.Store.Close()

	assertClientCache := func(step string, c *llm.Client, wantRet string, wantDisable bool) {
		t.Helper()
		if c.PromptCacheRetention != wantRet || c.DisablePromptCache != wantDisable {
			t.Fatalf("%s: client prompt cache = (retention=%q, disable=%v), want (retention=%q, disable=%v)",
				step, c.PromptCacheRetention, c.DisablePromptCache, wantRet, wantDisable)
		}
	}

	assertClientCache("Setup default anthropic/claude-inherit", a1.Cfg.Client, "1h", true)

	if _, _, _, err := a1.SwitchModel("anthropic", "claude-enabled"); err != nil {
		t.Fatalf("SwitchModel(claude-enabled): %v", err)
	}
	assertClientCache("SwitchModel anthropic/claude-enabled", a1.Cfg.Client, "1h", false)

	if _, _, _, err := a1.SwitchModel("anthropic", "claude-5m"); err != nil {
		t.Fatalf("SwitchModel(claude-5m): %v", err)
	}
	assertClientCache("SwitchModel anthropic/claude-5m", a1.Cfg.Client, "5m", false)

	if _, _, _, err := a1.SwitchModel("openai", "gpt-from-file"); err != nil {
		t.Fatalf("SwitchModel(gpt-from-file): %v", err)
	}
	assertClientCache("SwitchModel openai/gpt-from-file", a1.Cfg.Client, "24h", true)

	if _, _, _, err := a1.SwitchModel("openai", "gpt-mem"); err != nil {
		t.Fatalf("SwitchModel(gpt-mem): %v", err)
	}
	assertClientCache("SwitchModel openai/gpt-mem", a1.Cfg.Client, "in_memory", false)

	// Part 2: Switching from a model with retention/disable set to a plain model
	// with no defaults clears both fields cleanly.
	root2 := t.TempDir()
	cfg2 := `{
		"defaultProvider": "p",
		"defaultModel": "custom",
		"providers": {
			"p": {
				"baseUrl": "https://api.example.com/v1",
				"api": "anthropic",
				"apiKey": "$OPENAI_API_KEY",
				"models": [
					{"id": "custom", "promptCacheRetention": "1h", "disablePromptCache": true},
					{"id": "plain"}
				]
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(root2, ".nook.json"), []byte(cfg2), 0o600); err != nil {
		t.Fatal(err)
	}
	a2, err := Setup(Params{WorkspaceTrust: "trust", Root: root2, MaxSteps: 5})
	if err != nil {
		t.Fatalf("Setup(root2): %v", err)
	}
	defer a2.Store.Close()
	assertClientCache("Setup p/custom", a2.Cfg.Client, "1h", true)

	if _, _, _, err := a2.SwitchModel("p", "plain"); err != nil {
		t.Fatalf("SwitchModel(plain): %v", err)
	}
	assertClientCache("SwitchModel p/plain clears prior model cache settings", a2.Cfg.Client, "", false)

	// Part 3: Invalid promptCacheRetention is rejected during Setup.
	root3 := t.TempDir()
	cfg3 := `{
		"defaultProvider": "p",
		"providers": {
			"p": {
				"baseUrl": "https://api.example.com/v1",
				"api": "responses",
				"apiKey": "$OPENAI_API_KEY",
				"model": "m",
				"promptCacheRetention": "7d"
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(root3, ".nook.json"), []byte(cfg3), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Setup(Params{WorkspaceTrust: "trust", Root: root3, MaxSteps: 5}); err == nil || !strings.Contains(err.Error(), "promptCacheRetention") {
		t.Fatalf("Setup(invalid retention) = %v, want promptCacheRetention validation error", err)
	}
}
