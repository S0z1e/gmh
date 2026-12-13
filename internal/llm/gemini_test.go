package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeminiEndpointNormalization(t *testing.T) {
	cases := []struct {
		base, model, want string
	}{
		{"", "gemini-2.5-pro", "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse"},
		{"https://generativelanguage.googleapis.com", "models/gemini-2.5-flash", "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse"},
		{"https://proxy.example.com/v1", "gemini-2.5-pro", "https://proxy.example.com/v1/models/gemini-2.5-pro:streamGenerateContent?alt=sse"},
		{"https://proxy.example.com/v1beta/", "gemini-2.5-pro", "https://proxy.example.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse"},
	}
	for _, tc := range cases {
		if got := geminiEndpoint(tc.base, tc.model); got != tc.want {
			t.Errorf("geminiEndpoint(%q, %q) = %q, want %q", tc.base, tc.model, got, tc.want)
		}
	}
}

func TestGeminiStreamTextThinkingAndUsage(t *testing.T) {
	var gotPath, gotQuery, gotAuth, gotGoogKey string
	var gotReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotGoogKey = r.Header.Get("x-goog-api-key")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotReq)

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"step 1","thought":true}]}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hello "}]}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Gemini!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":15,"thoughtsTokenCount":10,"cachedContentTokenCount":50,"totalTokenCount":145}}`+"\n\n")
	}))
	defer srv.Close()

	c := &Client{
		BaseURL:   srv.URL,
		APIKey:    "gem-secret-key",
		Model:     "gemini-2.5-pro",
		API:       "gemini",
		MaxTokens: 4096,
		Effort:    "medium",
		SamplingParams: map[string]any{
			"temperature": 0.2,
			"top_p":       0.9,
		},
	}

	var streamed, thought strings.Builder
	var doneMsg Message
	var doneUsage Usage
	err := c.Stream(context.Background(), []Message{
		{Role: "system", Content: "Be concise."},
		{Role: "user", Content: "hi", Images: []Image{{MediaType: "image/png", Data: "iVBORw0KGgo="}}},
	}, nil, func(s string) {
		streamed.WriteString(s)
	}, func(m Message, u Usage) {
		doneMsg = m
		doneUsage = u
	}, func(th string) {
		thought.WriteString(th)
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || gotQuery != "alt=sse" {
		t.Fatalf("unexpected request path=%q query=%q", gotPath, gotQuery)
	}
	if gotAuth != "" {
		t.Fatalf("expected no Authorization header for Gemini, got %q", gotAuth)
	}
	if gotGoogKey != "gem-secret-key" {
		t.Fatalf("x-goog-api-key = %q, want gem-secret-key", gotGoogKey)
	}
	if thought.String() != "step 1" {
		t.Fatalf("thinking = %q, want 'step 1'", thought.String())
	}
	if streamed.String() != "Hello Gemini!" || doneMsg.Content != "Hello Gemini!" {
		t.Fatalf("content = %q / %q, want 'Hello Gemini!'", streamed.String(), doneMsg.Content)
	}
	if doneMsg.FinishReason != "stop" {
		t.Fatalf("finish_reason = %q, want stop", doneMsg.FinishReason)
	}
	if doneUsage.PromptTokens != 120 || doneUsage.CompletionTokens != 25 || doneUsage.CachedTokens != 50 || !doneUsage.CacheUsageReported || doneUsage.ReasoningTokens != 10 || doneUsage.TotalTokens != 145 {
		t.Fatalf("usage = %+v", doneUsage)
	}
	genCfg, _ := gotReq["generationConfig"].(map[string]any)
	if genCfg["maxOutputTokens"] != float64(4096) {
		t.Fatalf("maxOutputTokens = %v, want 4096", genCfg["maxOutputTokens"])
	}
	tc, _ := genCfg["thinkingConfig"].(map[string]any)
	if tc["includeThoughts"] != true || tc["thinkingBudget"] != float64(8192) {
		t.Fatalf("thinkingConfig = %v", tc)
	}
	// Verify image inlineData + text part in user contents.
	contents, _ := gotReq["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("contents len = %d, want 1", len(contents))
	}
	parts, _ := contents[0].(map[string]any)["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("user parts len = %d, want 2 (image + text)", len(parts))
	}
	if _, ok := parts[0].(map[string]any)["inlineData"]; !ok {
		t.Fatalf("first part missing inlineData: %v", parts[0])
	}
}

func TestGeminiToolCallsAndMultiTurnReplay(t *testing.T) {
	var seenReq geminiRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &seenReq)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"main.go"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":10,"totalTokenCount":50}}`+"\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "k", Model: "gemini-2.5-flash", API: "google-generative-ai"}
	history := []Message{
		{Role: "user", Content: "inspect repo"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{
				{ID: "c1", Type: "function", Function: FunctionCall{Name: "read", Arguments: `{"path":"a.go"}`}},
				{ID: "c2", Type: "function", Function: FunctionCall{Name: "grep", Arguments: `{"pattern":"main"}`}},
			},
		},
		{Role: "tool", ToolCallID: "c1", Content: "package main"},
		{Role: "tool", ToolCallID: "c2", Content: "not found", ToolError: true},
	}
	tools := []ToolDef{
		Tool("read", "read a file", `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"path":{"type":"string"}},"required":["path"]}`),
	}

	var gotMsg Message
	err := c.Stream(context.Background(), history, tools, nil, func(m Message, _ Usage) {
		gotMsg = m
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotMsg.FinishReason != "tool_calls" || len(gotMsg.ToolCalls) != 1 {
		t.Fatalf("gotMsg = %+v", gotMsg)
	}
	if gotMsg.ToolCalls[0].ID != "call_gemini_1" || gotMsg.ToolCalls[0].Function.Name != "read" || gotMsg.ToolCalls[0].Function.Arguments != `{"path":"main.go"}` {
		t.Fatalf("tool call = %+v", gotMsg.ToolCalls[0])
	}
	// Verify schema sanitization stripped $schema and additionalProperties.
	if len(seenReq.Tools) != 1 || len(seenReq.Tools[0].FunctionDeclarations) != 1 {
		t.Fatalf("tools sent = %+v", seenReq.Tools)
	}
	params := string(seenReq.Tools[0].FunctionDeclarations[0].Parameters)
	if strings.Contains(params, "additionalProperties") || strings.Contains(params, "$schema") {
		t.Fatalf("unsanitized schema sent to Gemini: %s", params)
	}
	// Verify the two consecutive tool messages merged into one user turn with functionResponse parts.
	if len(seenReq.Contents) != 3 {
		t.Fatalf("contents len = %d, want 3 (user, model, merged tool-user)", len(seenReq.Contents))
	}
	toolTurn := seenReq.Contents[2]
	if toolTurn.Role != "user" || len(toolTurn.Parts) != 2 {
		t.Fatalf("merged tool turn = %+v", toolTurn)
	}
	if toolTurn.Parts[0].FunctionResponse == nil || toolTurn.Parts[0].FunctionResponse.Name != "read" || toolTurn.Parts[0].FunctionResponse.Response["output"] != "package main" {
		t.Fatalf("first functionResponse = %+v", toolTurn.Parts[0].FunctionResponse)
	}
	if toolTurn.Parts[1].FunctionResponse == nil || toolTurn.Parts[1].FunctionResponse.Name != "grep" || toolTurn.Parts[1].FunctionResponse.Response["error"] != "not found" {
		t.Fatalf("second functionResponse = %+v", toolTurn.Parts[1].FunctionResponse)
	}
}

func TestGeminiStreamErrorsAndTruncation(t *testing.T) {
	t.Run("missing_finish_reason_is_protocol_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"cut off"}]}}]}`+"\n\n")
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, APIKey: "k", Model: "gemini-2.5-pro", API: "gemini"}
		err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, nil, nil)
		var pe *ProtocolError
		if !errors.As(err, &pe) {
			t.Fatalf("err = %v, want ProtocolError", err)
		}
	})

	t.Run("max_tokens_drops_incomplete_tool_calls", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"partial"},{"functionCall":{"name":"write","args":{"path":"x"}}}]},"finishReason":"MAX_TOKENS"}]}`+"\n\n")
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, APIKey: "k", Model: "gemini-2.5-pro", API: "gemini"}
		var got Message
		if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, func(m Message, _ Usage) { got = m }, nil); err != nil {
			t.Fatal(err)
		}
		if got.FinishReason != "max_tokens" || len(got.ToolCalls) != 0 || got.Content != "partial" {
			t.Fatalf("got = %+v, want max_tokens with no tool calls", got)
		}
	})

	t.Run("mid_stream_error_payload", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"error":{"status":"RESOURCE_EXHAUSTED","code":429,"message":"quota exceeded"}}`+"\n\n")
		}))
		defer srv.Close()
		c := &Client{BaseURL: srv.URL, APIKey: "k", Model: "gemini-2.5-pro", API: "gemini"}
		err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, nil, nil, nil)
		var se *StreamError
		if !errors.As(err, &se) || se.Type != "RESOURCE_EXHAUSTED" || se.StatusCode != 429 || !IsRetryable(err) {
			t.Fatalf("err = %#v (%v), want retryable RESOURCE_EXHAUSTED StreamError", se, err)
		}
	})
}

func TestGeminiThoughtSignatureCaptureReplayAndNoLeak(t *testing.T) {
	var turn int
	var secondReq geminiRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn++
		raw, _ := io.ReadAll(r.Body)
		if turn == 2 {
			_ = json.Unmarshal(raw, &secondReq)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if turn == 1 {
			fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"fc1","name":"read","args":{"path":"a.go"}},"thoughtSignature":"sig-opaque-123"}]},"finishReason":"STOP"}]}`+"\n\n")
			return
		}
		fmt.Fprint(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"all good"}]},"finishReason":"STOP"}]}`+"\n\n")
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "k", Model: "gemini-2.5-pro", API: "gemini"}
	var first Message
	if err := c.Stream(context.Background(), []Message{{Role: "user", Content: "check"}}, nil, nil, func(m Message, _ Usage) { first = m }, nil); err != nil {
		t.Fatal(err)
	}
	if first.GeminiThoughtSignatures["fc1"] != "sig-opaque-123" {
		t.Fatalf("captured signatures = %v, want fc1=sig-opaque-123", first.GeminiThoughtSignatures)
	}
	// Replay into Gemini turn 2: thoughtSignature must be echoed back on the functionCall part.
	history := []Message{
		{Role: "user", Content: "check"},
		first,
		{Role: "tool", ToolCallID: "fc1", Content: "package main"},
	}
	if err := c.Stream(context.Background(), history, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(secondReq.Contents) < 2 || len(secondReq.Contents[1].Parts) != 1 || secondReq.Contents[1].Parts[0].ThoughtSignature != "sig-opaque-123" {
		t.Fatalf("replayed model parts = %+v, want thoughtSignature preserved", secondReq.Contents)
	}
	// OpenAI chat wire format must never leak gemini_thought_signatures.
	wire, err := json.Marshal(toChatWireMessages(history))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "sig-opaque-123") || strings.Contains(string(wire), "thought_signature") {
		t.Fatalf("Gemini thought signature leaked into chat wire payload: %s", wire)
	}
}
