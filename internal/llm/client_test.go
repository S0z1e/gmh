package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The provider splits tool-call arguments across SSE deltas; the client
// must reassemble them exactly, or the tool JSON will not parse.
func TestStreamAccumulatesFragmentedToolCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("wrong path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("wrong auth: %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// Two fragments of the same tool call, index 0.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read\",\"arguments\":\"{\\\"path\\\":\\\"\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"README.md\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model"}
	var got Message
	err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) { got = m }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ToolCalls) != 1 {
		t.Fatalf("want 1 tool call, got %d", len(got.ToolCalls))
	}
	if got.ToolCalls[0].Function.Name != "read" {
		t.Fatalf("want read, got %s", got.ToolCalls[0].Function.Name)
	}
	if want := `{"path":"README.md"}`; got.ToolCalls[0].Function.Arguments != want {
		t.Fatalf("arguments = %q, want %q", got.ToolCalls[0].Function.Arguments, want)
	}
}

// The client must ask for usage in the streaming Chat Completions
// request (stream_options.include_usage), or a spec-compliant
// provider sends no usage object at all and the turn reports 0
// tokens. The final usage-only chunk (empty choices) must be picked
// up by the parser.
func TestStreamChatRequestsUsage(t *testing.T) {
	var body struct {
		StreamOptions *streamOptions `json:"stream_options"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decoding request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		// Usage-only final chunk, as OpenAI sends with include_usage.
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model"}
	var gotUsage Usage
	err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) { gotUsage = u }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if body.StreamOptions == nil || !body.StreamOptions.IncludeUsage {
		t.Fatalf("stream_options = %+v, want {include_usage:true}", body.StreamOptions)
	}
	if gotUsage.PromptTokens != 12 || gotUsage.CompletionTokens != 3 || gotUsage.TotalTokens != 15 || gotUsage.CachedTokens != 4 {
		t.Fatalf("usage = %+v, want prompt 12 (cached 4) completion 3 total 15", gotUsage)
	}
}

// A stream that ends without [DONE] was cut off mid-reply: fail
// loudly instead of returning a half-accumulated tool call as if it
// were complete.
func TestStreamChatRequiresDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"half a\"}}]}\n\n")
		// No [DONE]; the handler just returns, closing the stream.
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model"}
	err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil)
	if err == nil || !strings.Contains(err.Error(), "without [DONE]") {
		t.Fatalf("err = %v, want a missing-[DONE] error", err)
	}
}

func TestEndpointNormalisation(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.openconsole.cn":    "https://www.openconsole.cn/v1/chat/completions",
		"https://www.openconsole.cn/v1": "https://www.openconsole.cn/v1/chat/completions",
		"https://api.openai.com/v1":     "https://api.openai.com/v1/chat/completions",
		"https://x.example.com/v1/":     "https://x.example.com/v1/chat/completions",
	} {
		c := &Client{BaseURL: in}
		if got := c.endpoint(); got != want {
			t.Errorf("endpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

// SamplingParams merge into the Chat Completions request body,
// Structural keys must never be overridden by them.
func TestStreamChatMergesSamplingParamsAndMaxTokens(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{
		BaseURL: srv.URL, APIKey: "test-key", Model: "test-model",
		MaxTokens:      16384,
		SamplingParams: map[string]any{"temperature": 0.7, "top_p": 0.95, "model": "evil", "max_tokens": 1},
	}
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if body["temperature"] != 0.7 || body["top_p"] != 0.95 {
		t.Fatalf("sampling params missing: %+v", body)
	}
	if body["max_tokens"] != float64(16384) {
		t.Fatalf("max_tokens = %v, want 16384", body["max_tokens"])
	}
	if body["model"] != "test-model" {
		t.Fatalf("model = %v, samplingParams must not override it", body["model"])
	}
}

func TestStreamChatSendsReasoningEffort(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", Effort: "high"}
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if body["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort = %v, want high: %+v", body["reasoning_effort"], body)
	}

	// Unset effort omits the field entirely.
	body = nil
	c.Effort = ""
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Fatalf("reasoning_effort must be absent without effort: %+v", body)
	}
}

// PromptCacheKey is sent as prompt_cache_key on chat completions
// and omitted when empty; a sampling param must never override it.
func TestStreamChatSendsPromptCacheKey(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", PromptCacheKey: "20261112-153000"}
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if body["prompt_cache_key"] != "20261112-153000" {
		t.Fatalf("prompt_cache_key = %v, want 20261112-153000: %+v", body["prompt_cache_key"], body)
	}

	// Unset key omits the field entirely.
	body = nil
	c.PromptCacheKey = ""
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["prompt_cache_key"]; ok {
		t.Fatalf("prompt_cache_key must be absent without a key: %+v", body)
	}

	// A sampling param named prompt_cache_key must not override it.
	body = nil
	c.PromptCacheKey = "20261112-153000"
	c.SamplingParams = map[string]any{"prompt_cache_key": "evil"}
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if body["prompt_cache_key"] != "20261112-153000" {
		t.Fatalf("prompt_cache_key = %v, want 20261112-153000: %+v", body["prompt_cache_key"], body)
	}
}

// PromptCacheRetention is sent as prompt_cache_retention on chat completions
// when set, omitted when empty, and never overridden by SamplingParams.
func TestStreamChatSendsPromptCacheRetention(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", PromptCacheRetention: "24h"}
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if body["prompt_cache_retention"] != "24h" {
		t.Fatalf("prompt_cache_retention = %v, want 24h: %+v", body["prompt_cache_retention"], body)
	}

	// Unset retention omits the field entirely.
	body = nil
	c.PromptCacheRetention = ""
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["prompt_cache_retention"]; ok {
		t.Fatalf("prompt_cache_retention must be absent when empty: %+v", body)
	}

	// SamplingParams must neither override nor inject prompt_cache_retention.
	body = nil
	c.SamplingParams = map[string]any{"prompt_cache_retention": "evil"}
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["prompt_cache_retention"]; ok {
		t.Fatalf("sampling param must not inject prompt_cache_retention: %+v", body)
	}

	body = nil
	c.PromptCacheRetention = "in_memory"
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if body["prompt_cache_retention"] != "in_memory" {
		t.Fatalf("prompt_cache_retention = %v, want in_memory: %+v", body["prompt_cache_retention"], body)
	}
}

// Config headers are sent; auth and framing headers are never taken
// from the config, or a stray Authorization would replace the real key.
func TestStreamChatSendsConfigHeaders(t *testing.T) {
	var gotCustom, gotAuth, gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCustom = r.Header.Get("X-Custom")
		gotAuth = r.Header.Get("Authorization")
		gotKey = r.Header.Get("X-Api-Key")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := &Client{
		BaseURL: srv.URL, APIKey: "test-key", Model: "test-model",
		Headers: map[string]string{"X-Custom": "yes", "Authorization": "Bearer evil", "X-Api-Key": "bad"},
	}
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, u Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if gotCustom != "yes" {
		t.Fatalf("X-Custom = %q, want yes", gotCustom)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("Authorization = %q, want Bearer test-key", gotAuth)
	}
	if gotKey != "" {
		t.Fatalf("X-Api-Key = %q, want empty", gotKey)
	}
}

func TestClientCloneCopiesConfigAndIsolatesTraceState(t *testing.T) {
	if (*Client)(nil).Clone() != nil || (*Client)(nil).CloneWithCacheKey("k") != nil {
		t.Fatal("nil Client clone should return nil")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	orig := &Client{
		BaseURL:              srv.URL,
		APIKey:               "secret",
		Provider:             "prov",
		Model:                "m1",
		API:                  "chat",
		MaxTokens:            4096,
		SamplingParams:       map[string]any{"temperature": 0.2},
		Thinking:             "adaptive",
		Effort:               "high",
		Timeout:              30 * time.Second,
		IdleTimeout:          15 * time.Second,
		PromptCacheKey:       "sess-parent",
		PromptCacheRetention: "24h",
		DisablePromptCache:   true,
		Headers:              map[string]string{"X-Test": "1"},
		HTTP:                 &http.Client{Timeout: 12 * time.Second},
	}

	// Step 1 on orig populates orig.previousTrace.
	var origTraces []RequestTrace
	ctxOrig := WithRequestObserver(context.Background(), func(tr RequestTrace) { origTraces = append(origTraces, tr) })
	msgs1 := []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "turn 1"}}
	if err := orig.Stream(ctxOrig, msgs1, nil, nil, func(Message, Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if len(origTraces) != 1 || origTraces[0].Relation != "baseline" {
		t.Fatalf("orig step 1 trace = %+v", origTraces)
	}

	cloned := orig.CloneWithCacheKey("sess-parent:isolated")
	if cloned == orig || cloned.HTTP == orig.HTTP {
		t.Fatal("Clone must return distinct Client and http.Client pointers")
	}
	if cloned.BaseURL != orig.BaseURL || cloned.APIKey != orig.APIKey || cloned.Provider != orig.Provider ||
		cloned.Model != orig.Model || cloned.API != orig.API || cloned.MaxTokens != orig.MaxTokens ||
		cloned.Thinking != orig.Thinking || cloned.Effort != orig.Effort || cloned.Timeout != orig.Timeout ||
		cloned.IdleTimeout != orig.IdleTimeout || cloned.PromptCacheRetention != orig.PromptCacheRetention ||
		cloned.DisablePromptCache != orig.DisablePromptCache || cloned.PromptCacheKey != "sess-parent:isolated" ||
		cloned.HTTP.Timeout != orig.HTTP.Timeout || cloned.Headers["X-Test"] != "1" || cloned.SamplingParams["temperature"] != 0.2 {
		t.Fatalf("CloneWithCacheKey missed fields: got %+v", cloned)
	}

	// Mutating cloned maps/HTTP must not affect orig.
	cloned.Headers["X-Test"] = "mutated"
	cloned.SamplingParams["temperature"] = 0.9
	cloned.HTTP.Timeout = time.Second
	if orig.Headers["X-Test"] != "1" || orig.SamplingParams["temperature"] != 0.2 || orig.HTTP.Timeout != 12*time.Second {
		t.Fatal("mutating cloned maps/HTTP mutated orig")
	}

	// Streaming an unrelated request on cloned must start with baseline (fresh previousTrace)
	// and must NOT clobber orig's previousTrace.
	var cloneTraces []RequestTrace
	ctxClone := WithRequestObserver(context.Background(), func(tr RequestTrace) { cloneTraces = append(cloneTraces, tr) })
	if err := cloned.Stream(ctxClone, []Message{{Role: "system", Content: "other"}, {Role: "user", Content: "isolated"}}, nil, nil, func(Message, Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if len(cloneTraces) != 1 || cloneTraces[0].Relation != "baseline" {
		t.Fatalf("cloned trace did not start fresh baseline: %+v", cloneTraces)
	}

	// Step 2 on orig must still see Relation == "append" against Step 1.
	msgs2 := append(msgs1, Message{Role: "assistant", Content: "ok"}, Message{Role: "user", Content: "turn 2"})
	if err := orig.Stream(ctxOrig, msgs2, nil, nil, func(Message, Usage) {}, nil); err != nil {
		t.Fatal(err)
	}
	if len(origTraces) != 2 || origTraces[1].Relation != "append" || origTraces[1].SharedMessages != len(origTraces[0].MessageHashes) {
		t.Fatalf("cloned request clobbered orig previousTrace: traces=%+v", origTraces)
	}
}
