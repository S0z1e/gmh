package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func BenchmarkStreamAnthropicDeltas(b *testing.B) {
	var body strings.Builder
	body.WriteString("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100}}}\n\n")
	body.WriteString("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for range 4000 {
		body.WriteString("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello world chunk \"}}\n\n")
	}
	body.WriteString("data: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	body.WriteString("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4000}}\n\n")
	body.WriteString("data: {\"type\":\"message_stop\"}\n\n")
	payload := []byte(body.String())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	c := &Client{
		BaseURL: srv.URL,
		APIKey:  "test",
		Model:   "claude-test",
		API:     "anthropic",
	}
	msgs := []Message{{Role: "user", Content: "hi"}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var got Message
		err := c.Stream(context.Background(), msgs, nil, nil, func(m Message, _ Usage) { got = m }, nil)
		if err != nil || len(got.Content) != 4000*len("hello world chunk ") {
			b.Fatalf("Stream: len=%d err=%v", len(got.Content), err)
		}
		_ = fmt.Sprint(len(got.Content))
	}
}
