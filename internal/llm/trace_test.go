package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTraceWireUsagePreservesInvalidAndOmittedTotals(t *testing.T) {
	for _, total := range []int{-1, 20} {
		o := &requestObservation{}
		ctx := context.WithValue(context.Background(), traceKey{}, o)
		traceWireUsage(ctx, Usage{TotalTokens: total}, fmt.Sprintf(`{"usage":{"total_tokens":%d}}`, total), false)
		traceWireUsage(ctx, Usage{PromptTokens: 10}, `{"usage":{"prompt_tokens":10}}`, false)
		if o.trace.Usage.TotalTokens != total || o.trace.TokensComplete || o.trace.PriceCountsComplete {
			t.Fatalf("omitted total lost or completed: %+v", o.trace)
		}
	}
}

func TestRequestTraceComparesActualWireRequests(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", "upstream-123")
		w.Header().Set("Authorization", "secret-response-header")
		w.WriteHeader(status)
		if status != 200 {
			fmt.Fprint(w, "secret-error-body")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}],\"usage\":{\"prompt_tokens\":100,\"total_tokens\":101,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	var traces []RequestTrace
	ctx := WithRequestObserver(context.Background(), func(trace RequestTrace) { traces = append(traces, trace) })
	c := &Client{BaseURL: srv.URL, Model: "test-model", APIKey: "secret-api-key", PromptCacheKey: "secret-session"}
	msgs := []Message{{Role: "system", Content: "secret-system"}, {Role: "user", Content: "secret-user"}}
	defs := []ToolDef{Tool("read", "read files", `{"type":"object"}`)}
	call := func() {
		t.Helper()
		_, _, err := c.Chat(ctx, msgs, defs, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	call()
	msgs = append(msgs, Message{Role: "assistant", Content: "secret-assistant"})
	call()
	call()
	msgs[1].Content = "changed-user"
	call()
	defs[0].Function.Description = "changed description"
	call()
	c.Effort = "high"
	call()
	c.PromptCacheKey = "another-session"
	call()
	want := []string{"baseline", "append", "identical", "rewrite", "identical", "identical", "baseline"}
	for i, trace := range traces {
		if trace.Relation != want[i] {
			t.Fatalf("trace %d relation=%s, want %s", i, trace.Relation, want[i])
		}
		if trace.Outcome != "complete" || trace.StatusCode != 200 || trace.UpstreamRequestID != "upstream-123" {
			t.Fatalf("trace %d: %+v", i, trace)
		}
		if trace.Usage == nil || !trace.Usage.CacheUsageReported {
			t.Fatalf("usage missing: %+v", trace)
		}
		if i > 0 && trace.PreviousID != traces[i-1].ID {
			t.Fatal("broken correlation")
		}
	}
	if traces[1].SharedMessages != 2 || traces[3].FirstChangedMessage == nil || *traces[3].FirstChangedMessage != 1 || !traces[4].ToolsChanged || !traces[5].SettingsChanged || !traces[6].ScopeChanged {
		t.Fatalf("wrong comparison: %+v", traces)
	}
	b, _ := json.Marshal(traces)
	for _, secret := range []string{"secret-", "changed-user", "changed description", srv.URL} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("trace leaked %s", secret)
		}
	}
	status = http.StatusForbidden
	_, _, err := c.Chat(ctx, msgs, defs, nil)
	if err == nil {
		t.Fatal("wanted HTTP error")
	}
	last := traces[len(traces)-1]
	if last.Outcome != "error" || last.StatusCode != 403 || last.Usage != nil {
		t.Fatalf("failed trace: %+v", last)
	}
	b, _ = json.Marshal(last)
	if strings.Contains(string(b), "secret-") {
		t.Fatal("error leaked to trace")
	}
}

func TestRequestTraceRetainsUsageOnInterruptedStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":1,\"cached_tokens\":80}}\n\n")
	}))
	defer srv.Close()
	var trace RequestTrace
	c := &Client{BaseURL: srv.URL, APIKey: "test", Model: "model"}
	ctx := WithRequestObserver(context.Background(), func(v RequestTrace) { trace = v })
	_, _, err := c.Chat(ctx, []Message{{Role: "user", Content: "test"}}, nil, nil)
	if err == nil || trace.Outcome != "error" || trace.Usage == nil || trace.Usage.CachedTokens != 80 || trace.Usage.TotalTokens != 101 {
		t.Fatalf("err=%v trace=%+v", err, trace)
	}
}

func TestRequestTraceDisabled(t *testing.T) {
	c := &Client{}
	c.traceRequest(context.Background(), []byte(`{"messages":[]}`))
	if c.previousTrace != nil {
		t.Fatal("tracking enabled without observer")
	}
}

func TestRequestTraceUsageEventsAcrossAPIs(t *testing.T) {
	for _, tc := range []struct {
		name, api, events   string
		wantError, hasUsage bool
		prompt, cached      int
		reported            bool
	}{
		{"chat_no_usage", "chat", "data: [DONE]\n\n", false, false, 0, 0, false},

		{"chat_empty_usage", "chat", "data: {\"usage\":{}}\n\ndata: [DONE]\n\n", false, false, 0, 0, false},
		{"chat_zero_usage", "chat", "data: {\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n", false, true, 0, 0, false},
		{"responses_empty_usage", "responses", "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{}}}\n\n", false, false, 0, 0, false},
		{"responses_zero_usage", "responses", "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n", false, true, 0, 0, false},
		{"anthropic_empty_usage", "anthropic", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{}}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{}}\n\ndata: {\"type\":\"message_stop\"}\n\n", false, false, 0, 0, false},
		{"anthropic_zero_usage", "anthropic", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":0}}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":0}}\n\ndata: {\"type\":\"message_stop\"}\n\n", false, true, 0, 0, false},
		{"chat_null_usage", "chat", "data: {\"usage\":null}\n\ndata: [DONE]\n\n", false, false, 0, 0, false},
		{"anthropic_no_usage", "anthropic", "data: {\"type\":\"message_stop\"}\n\n", false, false, 0, 0, false},
		{"anthropic_cutoff", "anthropic", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":90,\"cache_creation_input_tokens\":20}}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\n\n", true, true, 120, 90, true},
		{"responses_incomplete", "responses", "data: {\"type\":\"response.incomplete\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":3,\"total_tokens\":103,\"input_tokens_details\":{\"cached_tokens\":0}}}}\n\n", false, true, 100, 0, true},
		{"responses_cutoff", "responses", "data: {\"type\":\"response.created\",\"response\":{\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":80}}}}\n\n", true, true, 100, 80, true},
		{"responses_no_usage", "responses", "data: {\"type\":\"response.completed\",\"response\":{}}\n\n", false, false, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.events) }))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, APIKey: "test", Model: "model", API: tc.api}
			var trace RequestTrace
			ctx := WithRequestObserver(context.Background(), func(v RequestTrace) { trace = v })
			_, usage, err := c.Chat(ctx, []Message{{Role: "user", Content: "test"}}, nil, nil)
			if (err != nil) != tc.wantError {
				t.Fatalf("err=%v", err)
			}
			if (trace.Usage != nil) != tc.hasUsage {
				t.Fatalf("trace=%+v", trace)
			}
			if tc.hasUsage {
				u := trace.Usage
				if u.PromptTokens != tc.prompt || u.CachedTokens != tc.cached || u.CacheUsageReported != tc.reported || u.CacheReportedPromptTokens != tc.prompt {
					t.Fatalf("usage=%+v", u)
				}
				if !tc.wantError && (usage.CacheUsageReported != tc.reported || usage.CacheReportedPromptTokens != tc.prompt) {
					t.Fatalf("returned usage=%+v", usage)
				}
			}
		})
	}
}

func TestRequestTraceCapturesCacheKeyHashOnResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"output\":[],\"usage\":{\"input_tokens\":100,\"output_tokens\":5,\"total_tokens\":105,\"input_tokens_details\":{\"cached_tokens\":80}}}}\n\n")
	}))
	defer srv.Close()

	var traces []RequestTrace
	ctx := WithRequestObserver(context.Background(), func(trace RequestTrace) { traces = append(traces, trace) })
	c := &Client{
		BaseURL:        srv.URL,
		APIKey:         "secret-api-key",
		Model:          "test-model",
		API:            "responses",
		PromptCacheKey: "secret-responses-session",
	}
	msgs := []Message{
		{Role: "system", Content: "secret-system"},
		{Role: "user", Content: "secret-user"},
	}
	call := func() {
		t.Helper()
		if _, _, err := c.Chat(ctx, msgs, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	call()
	msgs = append(msgs, Message{Role: "assistant", Content: "secret-assistant"})
	call()
	c.PromptCacheRetention = "24h"
	call()
	c.PromptCacheKey = "another-responses-session"
	call()
	c.PromptCacheKey = ""
	call()

	wantKey1 := hashBytes([]byte(`"secret-responses-session"`))
	wantKey2 := hashBytes([]byte(`"another-responses-session"`))

	if traces[0].API != "responses" || traces[0].CacheKeyHash != wantKey1 || traces[0].Relation != "baseline" {
		t.Fatalf("trace[0] = %+v, want responses with CacheKeyHash=%s baseline", traces[0], wantKey1)
	}
	if traces[1].CacheKeyHash != wantKey1 || traces[1].ScopeChanged || traces[1].Relation != "append" || traces[1].SharedMessages != 1 {
		t.Fatalf("trace[1] = %+v, want same CacheKeyHash append shared=1", traces[1])
	}
	if traces[2].CacheKeyHash != wantKey1 || traces[2].ScopeChanged || !traces[2].SettingsChanged || traces[2].Relation != "identical" {
		t.Fatalf("trace[2] = %+v, want retention change tracked as SettingsChanged without ScopeChanged", traces[2])
	}
	if traces[3].CacheKeyHash != wantKey2 || !traces[3].ScopeChanged || traces[3].Relation != "baseline" {
		t.Fatalf("trace[3] = %+v, want new CacheKeyHash=%s ScopeChanged baseline", traces[3], wantKey2)
	}
	if traces[4].CacheKeyHash != "" || !traces[4].ScopeChanged || traces[4].Relation != "baseline" {
		t.Fatalf("trace[4] = %+v, want empty CacheKeyHash ScopeChanged baseline", traces[4])
	}

	b, _ := json.Marshal(traces)
	for _, secret := range []string{"secret-responses-session", "another-responses-session", "secret-system", "secret-user", "secret-assistant"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("trace leaked %s", secret)
		}
	}
}

func TestRequestTraceAnthropicRollingCacheControlPreservesAppend(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":80,\"cache_creation_input_tokens\":10,\"output_tokens\":0}}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	var traces []RequestTrace
	ctx := WithRequestObserver(context.Background(), func(trace RequestTrace) { traces = append(traces, trace) })
	c := &Client{
		BaseURL: srv.URL,
		APIKey:  "secret-api-key",
		Model:   "claude-sonnet-4-5",
		API:     "anthropic",
	}
	tools := []ToolDef{
		Tool("read", "read files", `{"type":"object","properties":{"path":{"type":"string"}}}`),
	}
	msgs := []Message{
		{Role: "system", Content: "secret-system"},
		{Role: "user", Content: "turn-0"},
	}
	call := func() {
		t.Helper()
		if _, _, err := c.Chat(ctx, msgs, tools, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Turn 0: baseline [user0]
	call()

	// Turn 1: append assistant(thinking+tool_use) + tool_result -> [user0, asst1, user2]
	// Breakpoints move to user0 (secondary) and user2 (primary).
	msgs = append(msgs,
		Message{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID: "c1", Type: "function",
				Function: FunctionCall{Name: "read", Arguments: `{"path":"a.go"}`},
			}},
			AnthropicContent: []AnthropicContentBlock{
				{Type: "thinking", Thinking: "secret-thought", Signature: "sig"},
				{Type: "tool_use", ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"a.go"}`)},
			},
		},
		Message{Role: "tool", ToolCallID: "c1", Content: "result-1"},
	)
	call()

	// Turn 2: append assistant(text) + user -> [user0, asst1, user2, asst3, user4]
	// Rolling breakpoint leaves user0 completely; trace must still report pure append.
	msgs = append(msgs,
		Message{Role: "assistant", Content: "reply-1"},
		Message{Role: "user", Content: "turn-2"},
	)
	call()

	// Turn 3: append again so user2 also loses its cache_control marker.
	msgs = append(msgs,
		Message{Role: "assistant", Content: "reply-2"},
		Message{Role: "user", Content: "turn-3"},
	)
	call()

	// Turn 4: disable prompt cache on identical prefix — hashes for system/tools/messages
	// must stay stable while wire RequestHash reflects the actual body difference.
	c.DisablePromptCache = true
	call()

	// Turn 5: real mutation of an earlier message must still be caught as rewrite.
	msgs[1].Content = "rewritten-turn-0"
	call()

	// Turn 6: real system mutation must still set SystemChanged.
	msgs[0].Content = "changed-system"
	call()

	// Turn 7: real tool mutation must still set ToolsChanged.
	tools[0].Function.Description = "changed-tool-desc"
	call()

	if traces[0].Relation != "baseline" || traces[0].SharedMessages != 0 {
		t.Fatalf("trace[0] = %+v, want baseline shared=0", traces[0])
	}
	for _, tc := range []struct {
		idx, wantShared int
	}{{1, 1}, {2, 3}, {3, 5}} {
		tr := traces[tc.idx]
		if tr.Relation != "append" || tr.SharedMessages != tc.wantShared || tr.FirstChangedMessage != nil || tr.SystemChanged || tr.ToolsChanged || tr.ScopeChanged {
			t.Fatalf("trace[%d] = %+v, want append shared=%d with no mutations", tc.idx, tr, tc.wantShared)
		}
	}
	if traces[4].Relation != "identical" || traces[4].SharedMessages != 7 || traces[4].SystemChanged || traces[4].ToolsChanged || traces[4].RequestHash == traces[3].RequestHash {
		t.Fatalf("trace[4] = %+v, want identical prefix with distinct wire RequestHash", traces[4])
	}
	if traces[5].Relation != "rewrite" || traces[5].FirstChangedMessage == nil || *traces[5].FirstChangedMessage != 0 {
		t.Fatalf("trace[5] = %+v, want rewrite at message 0", traces[5])
	}
	if !traces[6].SystemChanged {
		t.Fatalf("trace[6] = %+v, want SystemChanged=true", traces[6])
	}
	if !traces[7].ToolsChanged {
		t.Fatalf("trace[7] = %+v, want ToolsChanged=true", traces[7])
	}

	// Verify traceRequest also handles backwards-compatible plain-string system
	// prompts alongside structured system arrays without error.
	cPlain := &Client{API: "anthropic", Model: "claude-sonnet-4-5"}
	var compatTraces []RequestTrace
	compatCtx := WithRequestObserver(context.Background(), func(tr RequestTrace) { compatTraces = append(compatTraces, tr) })
	runRawTrace := func(body string) {
		t.Helper()
		ctx2, finish := startRequestTrace(compatCtx)
		if err := cPlain.traceRequest(ctx2, []byte(body)); err != nil {
			t.Fatal(err)
		}
		finish(nil)
	}
	runRawTrace(`{"model":"m","system":"plain-sys","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	runRawTrace(`{"model":"m","system":"plain-sys","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	runRawTrace(`{"model":"m","system":"plain-sys-2","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	if compatTraces[0].SystemHash == "" || compatTraces[1].SystemChanged || !compatTraces[2].SystemChanged {
		t.Fatalf("plain string system compatibility broken: %+v", compatTraces)
	}
}

func TestRequestTraceGeminiPrefixAndFieldIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":15,"thoughtsTokenCount":10,"cachedContentTokenCount":50,"totalTokenCount":145}}`+"\n\n")
	}))
	defer srv.Close()

	var traces []RequestTrace
	ctx := WithRequestObserver(context.Background(), func(trace RequestTrace) { traces = append(traces, trace) })
	c := &Client{
		BaseURL:   srv.URL,
		APIKey:    "secret-gemini-key",
		Model:     "gemini-2.5-pro",
		API:       "gemini",
		MaxTokens: 4096,
		Effort:    "medium",
	}
	tools := []ToolDef{
		Tool("read", "read a file", `{"type":"object","properties":{"path":{"type":"string"}}}`),
		Tool("write", "write a file", `{"type":"object","properties":{"path":{"type":"string"}}}`),
		Tool("grep", "search files", `{"type":"object","properties":{"pattern":{"type":"string"}}}`),
	}
	msgs := []Message{
		{Role: "system", Content: "secret-gemini-system"},
		{Role: "user", Content: "secret-user-0"},
	}
	call := func() {
		t.Helper()
		if _, _, err := c.Chat(ctx, msgs, tools, nil); err != nil {
			t.Fatal(err)
		}
	}

	// 0: baseline (1 contents entry, 3 declared tools in 1 Gemini wrapper)
	call()

	// 1: multi-turn append (assistant tool call + tool result -> 3 contents entries)
	msgs = append(msgs,
		Message{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID: "c1", Type: "function",
				Function: FunctionCall{Name: "read", Arguments: `{"path":"a.go"}`},
			}},
		},
		Message{Role: "tool", ToolCallID: "c1", Content: "secret-tool-output"},
	)
	call()

	// 2: another append (assistant text + user follow-up -> 5 contents entries)
	msgs = append(msgs,
		Message{Role: "assistant", Content: "secret-model-reply"},
		Message{Role: "user", Content: "secret-user-2"},
	)
	call()

	// 3: change only systemInstruction -> only SystemChanged
	msgs[0].Content = "updated-gemini-system"
	call()

	// 4: change only tools (add a 4th tool) -> only ToolsChanged and ToolCount 3 -> 4
	tools = append(tools, Tool("bash", "run shell", `{"type":"object","properties":{"cmd":{"type":"string"}}}`))
	call()

	// 5: change only generationConfig (effort/sampling) -> only SettingsChanged
	c.Effort = "high"
	c.SamplingParams = map[string]any{"temperature": 0.3}
	call()

	// 6: mutate an earlier contents entry (index 2: tool result) -> exact divergence
	msgs[3].Content = "mutated-tool-output"
	call()

	// Verify baseline (0)
	if tr := traces[0]; tr.API != "gemini" || tr.Relation != "baseline" || len(tr.MessageHashes) != 1 || tr.SharedMessages != 0 || tr.ToolCount != 3 || tr.SystemHash == "" || tr.ToolsHash == "" || tr.SettingsHash == "" {
		t.Fatalf("trace[0] = %+v", tr)
	}
	if u := traces[0].Usage; u == nil || u.PromptTokens != 120 || u.CachedTokens != 50 || !u.CacheUsageReported || u.CacheReportedPromptTokens != 120 || u.CompletionTokens != 25 || u.ReasoningTokens != 10 || u.TotalTokens != 145 {
		t.Fatalf("trace[0].Usage = %+v", u)
	}

	// Verify appends (1, 2)
	if tr := traces[1]; tr.Relation != "append" || len(tr.MessageHashes) != 3 || tr.SharedMessages != 1 || tr.FirstChangedMessage != nil || tr.ToolCount != 3 || tr.SystemChanged || tr.ToolsChanged || tr.SettingsChanged || tr.ScopeChanged {
		t.Fatalf("trace[1] = %+v, want append shared=1 len=3 toolCount=3 no flag changes", tr)
	}
	if tr := traces[2]; tr.Relation != "append" || len(tr.MessageHashes) != 5 || tr.SharedMessages != 3 || tr.FirstChangedMessage != nil || tr.ToolCount != 3 || tr.SystemChanged || tr.ToolsChanged || tr.SettingsChanged || tr.ScopeChanged {
		t.Fatalf("trace[2] = %+v, want append shared=3 len=5 toolCount=3 no flag changes", tr)
	}

	// Verify systemInstruction isolation (3)
	if tr := traces[3]; tr.Relation != "identical" || tr.SharedMessages != 5 || !tr.SystemChanged || tr.ToolsChanged || tr.SettingsChanged || tr.ScopeChanged || tr.SystemHash == traces[2].SystemHash || tr.ToolsHash != traces[2].ToolsHash || tr.SettingsHash != traces[2].SettingsHash {
		t.Fatalf("trace[3] = %+v, want only SystemChanged", tr)
	}

	// Verify tools isolation + ToolCount (4)
	if tr := traces[4]; tr.Relation != "identical" || tr.SharedMessages != 5 || tr.ToolCount != 4 || tr.SystemChanged || !tr.ToolsChanged || tr.SettingsChanged || tr.ScopeChanged || tr.ToolsHash == traces[3].ToolsHash || tr.SystemHash != traces[3].SystemHash || tr.SettingsHash != traces[3].SettingsHash {
		t.Fatalf("trace[4] = %+v, want only ToolsChanged with ToolCount=4", tr)
	}

	// Verify generationConfig isolation (5)
	if tr := traces[5]; tr.Relation != "identical" || tr.SharedMessages != 5 || tr.ToolCount != 4 || tr.SystemChanged || tr.ToolsChanged || !tr.SettingsChanged || tr.ScopeChanged || tr.SettingsHash == traces[4].SettingsHash || tr.SystemHash != traces[4].SystemHash || tr.ToolsHash != traces[4].ToolsHash {
		t.Fatalf("trace[5] = %+v, want only SettingsChanged", tr)
	}

	// Verify earlier contents divergence (6)
	if tr := traces[6]; tr.Relation != "rewrite" || tr.SharedMessages != 2 || tr.FirstChangedMessage == nil || *tr.FirstChangedMessage != 2 || tr.SystemChanged || tr.ToolsChanged || tr.SettingsChanged || tr.ScopeChanged {
		t.Fatalf("trace[6] = %+v, want rewrite at index 2 (shared=2) with no other changes", tr)
	}

	// Verify canonical systemInstruction hashing (key order & whitespace invariant)
	cCanon := &Client{API: "google-generative-ai", Model: "gemini-2.5-pro"}
	var canonTraces []RequestTrace
	canonCtx := WithRequestObserver(context.Background(), func(tr RequestTrace) { canonTraces = append(canonTraces, tr) })
	runRaw := func(body string) {
		t.Helper()
		ctx2, finish := startRequestTrace(canonCtx)
		if err := cCanon.traceRequest(ctx2, []byte(body)); err != nil {
			t.Fatal(err)
		}
		finish(nil)
	}
	runRaw(`{"systemInstruction":{"role":"system","parts":[{"text":"hi"}]},"contents":[{"role":"user","parts":[{"text":"q"}]}]}`)
	runRaw(`{"systemInstruction": { "parts": [ { "text": "hi" } ], "role": "system" }, "contents":[{"role":"user","parts":[{"text":"q"}]}]}`)
	if canonTraces[0].API != "gemini" || canonTraces[0].ToolCount != 0 || canonTraces[1].SystemChanged || canonTraces[0].SystemHash != canonTraces[1].SystemHash {
		t.Fatalf("canonical systemInstruction hashing failed: %+v", canonTraces)
	}

	// Verify no secrets leaked into serialized traces.
	b, _ := json.Marshal(traces)
	for _, secret := range []string{"secret-gemini-key", "secret-gemini-system", "updated-gemini-system", "secret-user-0", "secret-tool-output", "mutated-tool-output", "secret-model-reply", "secret-user-2", srv.URL} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("trace leaked %s", secret)
		}
	}
}

func TestCountRequestToolsAcrossModes(t *testing.T) {
	cases := []struct {
		name string
		mode string
		raw  string
		want int
	}{
		{"empty", "gemini", "", 0},
		{"gemini_single_wrapper_three_decls", "gemini", `[{"functionDeclarations":[{"name":"a"},{"name":"b"},{"name":"c"}]}]`, 3},
		{"gemini_multi_wrapper", "gemini", `[{"functionDeclarations":[{"name":"a"},{"name":"b"}]},{"functionDeclarations":[{"name":"c"}]}]`, 3},
		{"gemini_non_function_tool", "gemini", `[{"googleSearch":{}}]`, 1},
		{"gemini_empty_decls", "gemini", `[{"functionDeclarations":[]}]`, 0},
		{"chat_two_tools", "chat", `[{"type":"function"},{"type":"function"}]`, 2},
		{"responses_two_tools", "responses", `[{"type":"function"},{"type":"function"}]`, 2},
		{"anthropic_two_tools", "anthropic", `[{"name":"a"},{"name":"b"}]`, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := countRequestTools(tc.mode, json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("countRequestTools(%q, %s) = %d, want %d", tc.mode, tc.raw, got, tc.want)
			}
		})
	}
}
