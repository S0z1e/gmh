package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamProviderErrors(t *testing.T) {
	for _, tc := range []struct {
		api, payload, code string
		retry              bool
	}{
		{"chat", `{"error":{"message":"too much context","type":"invalid_request_error","code":"context_length_exceeded"}}`, "context_length_exceeded", false},
		{"chat", `{"error":{"message":"busy","code":529}}`, "529", true},
		{"responses", `{"type":"error","message":"timeout","code":408}`, "408", true},
		{"responses", `{"type":"response.failed","response":{"error":{"message":"backend busy","code":"server_error"}}}`, "server_error", true},
		{"responses", `{"type":"error","error":{"message":"bad input","code":"context_length_exceeded"}}`, "context_length_exceeded", false},
		{"anthropic", `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`, "overloaded_error", true},
		{"anthropic", `{"type":"error","error":{"type":"invalid_request_error","message":"bad thinking"}}`, "invalid_request_error", false},
		{"gemini", `{"error":{"status":"RESOURCE_EXHAUSTED","code":429,"message":"quota exceeded"}}`, "RESOURCE_EXHAUSTED", true},
		{"gemini", `{"error":{"status":"UNAVAILABLE","message":"backend overloaded"}}`, "UNAVAILABLE", true},
		{"gemini", `{"error":{"status":"INVALID_ARGUMENT","code":400,"message":"missing thought_signature"}}`, "INVALID_ARGUMENT", false},
	} {
		t.Run(tc.api+tc.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "data: %s\n\n", tc.payload) }))
			defer srv.Close()
			client := &Client{BaseURL: srv.URL, API: tc.api, Model: "test", APIKey: "fake"}
			done := false
			err := client.Stream(context.Background(), nil, nil, nil, func(Message, Usage) { done = true }, nil)
			var stream *StreamError
			if !errors.As(err, &stream) || !strings.Contains(err.Error(), tc.code) || IsRetryable(err) != tc.retry || done {
				t.Fatalf("error=%v retry=%v done=%v", err, IsRetryable(err), done)
			}
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `data: {"type":"error","error":{"type":"not_found_error","message":"model: reader-small","parameter":"model"}}`+"\n\n")
	}))
	defer srv.Close()
	err := (&Client{BaseURL: srv.URL, API: "anthropic", Model: "reader-small", APIKey: "fake"}).Stream(context.Background(), nil, nil, nil, nil, nil)
	var stream *StreamError
	if !errors.As(err, &stream) || stream.Param != "model" || stream.Type != "not_found_error" || stream.Message != "model: reader-small" {
		t.Fatalf("stream error = %#v (%v)", stream, err)
	}
	for _, status := range []int{408, 529} {
		if !IsRetryable(&APIError{StatusCode: status}) {
			t.Fatalf("HTTP %d not retryable", status)
		}
	}
}
