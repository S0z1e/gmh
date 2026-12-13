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

	t.Run("braced_env_ref", func(t *testing.T) {
		t.Setenv("TEST_BRAVE_KEY", "braced-secret")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Subscription-Token") != "braced-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"web":{"results":[{"title":"OK","url":"https://ok.dev","description":"desc"}]}}`))
		}))
		defer srv.Close()
		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "brave", APIKey: "${TEST_BRAVE_KEY}", BaseURL: srv.URL}}
		out, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "go"})
		if err != nil || !strings.Contains(out, "[OK](https://ok.dev)") {
			t.Fatalf("braced env ref = %q, %v", out, err)
		}
	})

	t.Run("refuses_redirect_and_bad_scheme", func(t *testing.T) {
		targetHits := 0
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits++
			w.Write([]byte(`{"web":{"results":[]}}`))
		}))
		defer target.Close()
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer redir.Close()

		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "brave", APIKey: "secret", BaseURL: redir.URL}}
		if _, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "go"}); err == nil {
			t.Fatal("expected error on redirect")
		}
		if targetHits != 0 {
			t.Fatalf("redirect target received %d hits, want 0 (credentials must not follow redirects)", targetHits)
		}

		bad := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "searxng", BaseURL: "file:///etc/passwd"}}
		if _, err := bad.WebSearch(context.Background(), WebSearchArgs{Query: "go"}); err == nil || !strings.Contains(err.Error(), "http(s)") {
			t.Fatalf("expected scheme error, got %v", err)
		}
	})
}
