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

	t.Run("unconfigured_disable_fallback", func(t *testing.T) {
		t.Setenv("BRAVE_API_KEY", "")
		t.Setenv("TAVILY_API_KEY", "")
		t.Setenv("SEARXNG_URL", "")
		t.Setenv("EXA_API_KEY", "")
		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{DisableFallback: true}}
		if _, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "test"}); err == nil {
			t.Fatal("expected unconfigured error when fallback is disabled")
		}
	})

	t.Run("exa_json_and_sse", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("x-api-key") != "exa-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"Title: Exa Hit\\nURL: https://exa.ai\"}]}}\n\n"))
		}))
		defer srv.Close()
		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "exa", APIKey: "exa-secret", BaseURL: srv.URL}}
		out, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "golang"})
		if err != nil || !strings.Contains(out, "Exa Hit") || !strings.Contains(out, "(exa)") {
			t.Fatalf("exa = %q, %v", out, err)
		}
	})

	t.Run("duckduckgo", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<div class="result"><a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc">Go <b>Docs</b></a><a class="result__snippet">Official Go documentation</a></div>`))
		}))
		defer srv.Close()
		e := &Executor{Root: t.TempDir(), WebSearchConfig: &WebSearchConfig{Provider: "duckduckgo", BaseURL: srv.URL}}
		out, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "golang"})
		if err != nil || !strings.Contains(out, "[Go Docs](https://go.dev/doc)") || !strings.Contains(out, "Official Go documentation") {
			t.Fatalf("duckduckgo = %q, %v", out, err)
		}
	})

	t.Run("keyless_fallback_exa_then_ddg", func(t *testing.T) {
		t.Setenv("BRAVE_API_KEY", "")
		t.Setenv("TAVILY_API_KEY", "")
		t.Setenv("SEARXNG_URL", "")
		t.Setenv("EXA_API_KEY", "")

		exaFail := false
		exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if exaFail {
				w.WriteHeader(http.StatusTooManyRequests)
				w.Write([]byte("rate limited"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"Keyless Exa Result"}]}}`))
		}))
		defer exaSrv.Close()

		ddgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<a class="result__a" href="https://fallback.example">DDG Fallback</a><a class="result__snippet">Backup snippet</a>`))
		}))
		defer ddgSrv.Close()

		origExa, origDDG := defaultExaMCPURL, defaultDuckDuckGoURL
		defaultExaMCPURL, defaultDuckDuckGoURL = exaSrv.URL, ddgSrv.URL
		t.Cleanup(func() {
			defaultExaMCPURL, defaultDuckDuckGoURL = origExa, origDDG
		})

		e := &Executor{Root: t.TempDir()}
		// 1. Exa succeeds first.
		out, err := e.WebSearch(context.Background(), WebSearchArgs{Query: "test"})
		if err != nil || !strings.Contains(out, "Keyless Exa Result") {
			t.Fatalf("expected keyless exa fallback, got %q, %v", out, err)
		}

		// 2. Exa fails -> falls back to DuckDuckGo.
		exaFail = true
		out, err = e.WebSearch(context.Background(), WebSearchArgs{Query: "test"})
		if err != nil || !strings.Contains(out, "[DDG Fallback](https://fallback.example)") {
			t.Fatalf("expected ddg fallback, got %q, %v", out, err)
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
