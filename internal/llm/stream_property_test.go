package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPropertyLLMStreamFramingAndRejection covers Bug Group 17:
//   - Lossless text/thinking/signature accumulation across arbitrary chunk splits
//     and both LF (\n) and CRLF (\r\n) SSE framing.
//   - Fail-closed rejection of truncated streams (missing message_stop / [DONE]).
//   - Retryability classification consistency for StreamError.
func TestPropertyLLMStreamFramingAndRejection(t *testing.T) {
	rng := rand.New(rand.NewSource(1717))

	for trial := range 30 {
		crlf := rng.Intn(2) == 0
		sep := "\n"
		if crlf {
			sep = "\r\n"
		}
		nChunks := 1 + rng.Intn(40)
		var wantText, wantThinking strings.Builder
		var body strings.Builder
		writeEvent := func(ev string) {
			body.WriteString("data: ")
			body.WriteString(ev)
			body.WriteString(sep)
			body.WriteString(sep)
		}
		writeEvent(`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`)
		writeEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
		for i := range nChunks {
			tok := fmt.Sprintf("think-%d-%d ", trial, i)
			wantThinking.WriteString(tok)
			b, _ := json.Marshal(tok)
			writeEvent(fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":%s}}`, b))
		}
		writeEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-part-1"}}`)
		writeEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"-part-2"}}`)
		writeEvent(`{"type":"content_block_stop","index":0}`)
		writeEvent(`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
		for i := range nChunks {
			tok := fmt.Sprintf("chunk-%d-%d ", trial, i)
			wantText.WriteString(tok)
			b, _ := json.Marshal(tok)
			writeEvent(fmt.Sprintf(`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":%s}}`, b))
		}
		writeEvent(`{"type":"content_block_stop","index":1}`)
		writeEvent(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}`)
		truncate := trial%5 == 0
		if !truncate {
			writeEvent(`{"type":"message_stop"}`)
		}
		payload := []byte(body.String())

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(payload)
		}))
		c := &Client{BaseURL: srv.URL, APIKey: "k", Model: "m", API: "anthropic"}
		var got Message
		var streamedText, streamedThinking strings.Builder
		err := c.Stream(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil,
			func(s string) { streamedText.WriteString(s) },
			func(m Message, _ Usage) { got = m },
			func(s string) { streamedThinking.WriteString(s) },
		)
		srv.Close()
		if truncate {
			if err == nil {
				t.Fatalf("trial %d: truncated stream without message_stop succeeded", trial)
			}
			continue
		}
		if err != nil {
			t.Fatalf("trial %d (crlf=%v): unexpected Stream error: %v", trial, crlf, err)
		}
		if got.Content != wantText.String() || streamedText.String() != wantText.String() {
			t.Fatalf("trial %d: text mismatch", trial)
		}
		if streamedThinking.String() != wantThinking.String() {
			t.Fatalf("trial %d: thinking mismatch", trial)
		}
		if len(got.AnthropicContent) != 2 || got.AnthropicContent[0].Signature != "sig-part-1-part-2" || got.AnthropicContent[0].Thinking != wantThinking.String() {
			t.Fatalf("trial %d: Anthropic replay blocks corrupted: %+v", trial, got.AnthropicContent)
		}
	}

	// Retryability property: permanent auth/policy errors are NEVER retryable.
	nonRetryable := []StreamError{
		{Code: "authentication_error", StatusCode: 401},
		{Code: "invalid_api_key", StatusCode: 401},
		{Code: "permission_error", StatusCode: 403},
		{Code: "context_length_exceeded", StatusCode: 400},
		{Type: "invalid_request_error", StatusCode: 400},
	}
	for _, se := range nonRetryable {
		if IsRetryable(&se) {
			t.Fatalf("non-retryable StreamError %+v classified as retryable", se)
		}
	}
	retryable := []StreamError{
		{Type: "overloaded_error"},
		{Code: "rate_limit_exceeded"},
		{StatusCode: 503},
		{StatusCode: 429},
	}
	for _, se := range retryable {
		if !IsRetryable(&se) {
			t.Fatalf("retryable StreamError %+v classified as non-retryable", se)
		}
	}
}
