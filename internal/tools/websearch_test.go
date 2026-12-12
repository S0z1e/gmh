package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebSearchBackends(t *testing.T) {
	t.Run("brave", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Subscription-Token") != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"web":{"results":[{"title":"Go Docs","url":"https://go.dev","description":"The Go Programming Language"}]}}`))
		}))
		defer srv.Close()
		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "brave", APIKey: "secret", BaseURL: srv.URL}}
		res, err := e.Dispatch(context.Background(), WebSearchTool, `{"query":"golang","maxResults":3}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Text, "[Go Docs](https://go.dev)") {
			t.Fatalf("unexpected result: %q", res.Text)
		}
	})

	t.Run("tavily", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"results":[{"title":"Tavily Hit","url":"https://example.com","content":"Summary text"}]}`))
		}))
		defer srv.Close()
		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "tavily", APIKey: "tv-key", BaseURL: srv.URL}}
		out, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "test"})
		if err != nil || !strings.Contains(out, "[Tavily Hit](https://example.com)") {
			t.Fatalf("tavily = %q, %v", out, err)
		}
	})

	t.Run("searxng", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"results":[{"title":"SearX Hit","url":"https://searx.example","content":"Local search"}]}`))
		}))
		defer srv.Close()
		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "searxng", BaseURL: srv.URL}}
		out, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "test"})
		if err != nil || !strings.Contains(out, "[SearX Hit](https://searx.example)") {
			t.Fatalf("searxng = %q, %v", out, err)
		}
	})

	t.Run("unconfigured", func(t *testing.T) {
		t.Setenv("BRAVE_API_KEY", "")
		t.Setenv("TAVILY_API_KEY", "")
		t.Setenv("SEARXNG_URL", "")
		e := &Executor{Root: t.TempDir()}
		if _, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "test"}); err == nil {
			t.Fatal("expected unconfigured error")
		}
	})
}
