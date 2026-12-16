package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"nook/internal/buildinfo"
)

const WebSearchTool = "websearch"

var (
	defaultExaMCPURL     = "https://mcp.exa.ai/mcp"
	defaultDuckDuckGoURL = "https://html.duckduckgo.com/html/"
)

// WebSearchConfig configures the optional websearch backend.
// Provider may be "brave", "tavily", "searxng", "exa", or "duckduckgo".
// If empty, environment variables (BRAVE_API_KEY, TAVILY_API_KEY, SEARXNG_URL,
// EXA_API_KEY) are checked; if none are set and DisableFallback is false,
// websearch automatically falls back to keyless Exa MCP and then DuckDuckGo.
type WebSearchConfig struct {
	Provider        string `json:"provider,omitempty"`
	APIKey          string `json:"apiKey,omitempty"`
	BaseURL         string `json:"baseUrl,omitempty"`
	DisableFallback bool   `json:"disableFallback,omitempty"`
}

// WebSearchArgs are the arguments to the websearch tool.
type WebSearchArgs struct {
	Query      string `json:"query"`
	MaxResults int    `json:"maxResults,omitempty"`
}

type searchHit struct {
	Title   string
	URL     string
	Snippet string
}

func resolveEnvRef(val string) string {
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, "${") && strings.HasSuffix(val, "}") && len(val) > 3 {
		return os.Getenv(val[2 : len(val)-1])
	}
	if strings.HasPrefix(val, "$") && len(val) > 1 {
		return os.Getenv(val[1:])
	}
	return val
}

func resolveWebSearchConfig(cfg *WebSearchConfig) (provider, apiKey, baseURL string) {
	if cfg != nil {
		provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
		apiKey = resolveEnvRef(cfg.APIKey)
		baseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	}
	if provider == "" {
		switch {
		case os.Getenv("BRAVE_API_KEY") != "":
			provider = "brave"
		case os.Getenv("TAVILY_API_KEY") != "":
			provider = "tavily"
		case os.Getenv("SEARXNG_URL") != "":
			provider = "searxng"
		case os.Getenv("EXA_API_KEY") != "":
			provider = "exa"
		}
	}
	switch provider {
	case "brave":
		if apiKey == "" {
			apiKey = os.Getenv("BRAVE_API_KEY")
		}
		if baseURL == "" {
			baseURL = "https://api.search.brave.com/res/v1/web/search"
		}
	case "tavily":
		if apiKey == "" {
			apiKey = os.Getenv("TAVILY_API_KEY")
		}
		if baseURL == "" {
			baseURL = "https://api.tavily.com/search"
		}
	case "searxng":
		if baseURL == "" {
			baseURL = strings.TrimRight(os.Getenv("SEARXNG_URL"), "/")
		}
	case "exa":
		if apiKey == "" {
			apiKey = os.Getenv("EXA_API_KEY")
		}
		if baseURL == "" {
			baseURL = defaultExaMCPURL
		}
	case "duckduckgo":
		if baseURL == "" {
			baseURL = defaultDuckDuckGoURL
		}
	}
	return provider, apiKey, baseURL
}

func (e *Executor) WebSearch(ctx context.Context, a WebSearchArgs) (string, error) {
	query := strings.TrimSpace(a.Query)
	if query == "" {
		return "", fmt.Errorf("websearch requires a non-empty query")
	}
	maxResults := a.MaxResults
	if maxResults <= 0 {
		maxResults = 5
	}
	if maxResults > 10 {
		maxResults = 10
	}
	provider, apiKey, baseURL := resolveWebSearchConfig(e.WebSearchConfig)
	if provider == "" {
		if e.WebSearchConfig != nil && e.WebSearchConfig.DisableFallback {
			return "", fmt.Errorf("websearch is not configured: set webSearch in config.json or one of BRAVE_API_KEY, TAVILY_API_KEY, SEARXNG_URL, EXA_API_KEY")
		}
		client := newSearchHTTPClient()
		return searchKeylessFallback(ctx, client, query, maxResults)
	}
	if baseURL != "" {
		u, parseErr := url.Parse(baseURL)
		if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", fmt.Errorf("websearch (%s): baseUrl must be an http(s) URL with a host", provider)
		}
	}
	client := newSearchHTTPClient()
	var (
		hits []searchHit
		err  error
	)
	switch provider {
	case "brave":
		if apiKey == "" {
			return "", fmt.Errorf("websearch (brave) requires apiKey or BRAVE_API_KEY")
		}
		hits, err = searchBrave(ctx, client, baseURL, apiKey, query, maxResults)
	case "tavily":
		if apiKey == "" {
			return "", fmt.Errorf("websearch (tavily) requires apiKey or TAVILY_API_KEY")
		}
		hits, err = searchTavily(ctx, client, baseURL, apiKey, query, maxResults)
	case "searxng":
		if baseURL == "" {
			return "", fmt.Errorf("websearch (searxng) requires baseUrl or SEARXNG_URL")
		}
		hits, err = searchSearXNG(ctx, client, baseURL, query, maxResults)
	case "exa":
		text, exaErr := searchExaMCP(ctx, client, baseURL, apiKey, query, maxResults)
		if exaErr != nil {
			return "", exaErr
		}
		if strings.TrimSpace(text) == "" {
			return fmt.Sprintf("No results found for %q.", query), nil
		}
		return fmt.Sprintf("Search results for %q (exa):\n\n%s", query, strings.TrimSpace(text)), nil
	case "duckduckgo":
		hits, err = searchDuckDuckGo(ctx, client, baseURL, query, maxResults)
	default:
		return "", fmt.Errorf("unsupported websearch provider %q (supported: brave, tavily, searxng, exa, duckduckgo)", provider)
	}
	if err != nil {
		return "", err
	}
	return formatSearchHits(query, provider, hits), nil
}

func newSearchHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 20 * time.Second,
		// Do not forward search API credentials across HTTP redirects.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func formatSearchHits(query, provider string, hits []searchHit) string {
	if len(hits) == 0 {
		return fmt.Sprintf("No results found for %q.", query)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Search results for %q (%s):\n\n", query, provider)
	for i, h := range hits {
		fmt.Fprintf(&b, "%d. [%s](%s)\n", i+1, h.Title, h.URL)
		if h.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", strings.Join(strings.Fields(h.Snippet), " "))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func searchKeylessFallback(ctx context.Context, client *http.Client, query string, maxResults int) (string, error) {
	text, exaErr := searchExaMCP(ctx, client, defaultExaMCPURL, "", query, maxResults)
	if exaErr == nil && strings.TrimSpace(text) != "" {
		return fmt.Sprintf("Search results for %q (exa):\n\n%s", query, strings.TrimSpace(text)), nil
	}
	hits, ddgErr := searchDuckDuckGo(ctx, client, defaultDuckDuckGoURL, query, maxResults)
	if ddgErr == nil {
		return formatSearchHits(query, "duckduckgo", hits), nil
	}
	if exaErr != nil {
		return "", fmt.Errorf("websearch fallback failed: exa: %v; duckduckgo: %w", exaErr, ddgErr)
	}
	return "", fmt.Errorf("websearch fallback failed: exa returned empty; duckduckgo: %w", ddgErr)
}

func doSearchJSON(client *http.Client, req *http.Request, label string, dst any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s HTTP %d: %s", label, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("parse %s response: %w", label, err)
	}
	return nil
}

type contentResultsResponse struct {
	Results []struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Content string `json:"content"`
	} `json:"results"`
}

func (r *contentResultsResponse) toHits(maxResults int) []searchHit {
	hits := make([]searchHit, 0, min(len(r.Results), maxResults))
	for _, item := range r.Results {
		hits = append(hits, searchHit{Title: item.Title, URL: item.URL, Snippet: item.Content})
		if len(hits) >= maxResults {
			break
		}
	}
	return hits
}

func searchBrave(ctx context.Context, client *http.Client, baseURL, apiKey, query string, maxResults int) ([]searchHit, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("count", fmt.Sprintf("%d", maxResults))
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", apiKey)
	var parsed struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := doSearchJSON(client, req, "brave search", &parsed); err != nil {
		return nil, err
	}
	hits := make([]searchHit, 0, min(len(parsed.Web.Results), maxResults))
	for _, r := range parsed.Web.Results {
		hits = append(hits, searchHit{Title: r.Title, URL: r.URL, Snippet: r.Description})
		if len(hits) >= maxResults {
			break
		}
	}
	return hits, nil
}

func searchTavily(ctx context.Context, client *http.Client, baseURL, apiKey, query string, maxResults int) ([]searchHit, error) {
	payload, _ := json.Marshal(map[string]any{
		"api_key":     apiKey,
		"query":       query,
		"max_results": maxResults,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var parsed contentResultsResponse
	if err := doSearchJSON(client, req, "tavily search", &parsed); err != nil {
		return nil, err
	}
	return parsed.toHits(maxResults), nil
}

func searchSearXNG(ctx context.Context, client *http.Client, baseURL, query string, maxResults int) ([]searchHit, error) {
	endpoint := baseURL
	if !strings.HasSuffix(endpoint, "/search") {
		endpoint += "/search"
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("q", query)
	q.Set("format", "json")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	var parsed contentResultsResponse
	if err := doSearchJSON(client, req, "searxng", &parsed); err != nil {
		return nil, err
	}
	return parsed.toHits(maxResults), nil
}

// searchExaMCP calls the Exa Hosted MCP endpoint (https://mcp.exa.ai/mcp) via a
// single stateless JSON-RPC 2.0 tools/call request. Works without an API key
// (free tier) or with an optional x-api-key header.
func searchExaMCP(ctx context.Context, client *http.Client, baseURL, apiKey, query string, maxResults int) (string, error) {
	rpcReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "web_search_exa",
			"arguments": map[string]any{
				"query":      query,
				"numResults": maxResults,
				"type":       "auto",
			},
		},
	}
	payload, err := json.Marshal(rpcReq)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("exa mcp HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	rawJSON, err := extractMCPJSONPayload(resp.Header.Get("Content-Type"), body)
	if err != nil {
		return "", fmt.Errorf("exa mcp: %w", err)
	}

	var parsed struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		return "", fmt.Errorf("parse exa mcp response: %w", err)
	}
	if parsed.Error != nil {
		return "", fmt.Errorf("exa mcp error %d: %s", parsed.Error.Code, parsed.Error.Message)
	}
	var parts []string
	for _, c := range parsed.Result.Content {
		if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
			parts = append(parts, strings.TrimSpace(c.Text))
		}
	}
	text := strings.Join(parts, "\n\n")
	if parsed.Result.IsError {
		if text == "" {
			text = "unknown tool error"
		}
		return "", fmt.Errorf("exa mcp tool error: %s", text)
	}
	return text, nil
}

// extractMCPJSONPayload handles both application/json and text/event-stream (SSE)
// responses from Streamable HTTP MCP servers.
func extractMCPJSONPayload(contentType string, body []byte) ([]byte, error) {
	if !strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 {
			return nil, fmt.Errorf("empty response body")
		}
		if trimmed[0] == '{' {
			return trimmed, nil
		}
	}
	// Parse SSE lines: collect "data: ..." payloads and return the last valid JSON object.
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var lastJSON []byte
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		if json.Valid([]byte(data)) {
			lastJSON = []byte(data)
		}
	}
	if len(lastJSON) == 0 {
		return nil, fmt.Errorf("no JSON-RPC payload found in response")
	}
	return lastJSON, nil
}

var (
	ddgLinkRe    = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__a[^"]*"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	ddgSnippetRe = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</a>`)
	htmlTagRe    = regexp.MustCompile(`<[^>]+>`)
)

func stripHTMLTags(s string) string {
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, "")))
}

func unwrapDuckDuckGoURL(raw string) string {
	raw = html.UnescapeString(strings.TrimSpace(raw))
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if uddg := u.Query().Get("uddg"); uddg != "" {
		return uddg
	}
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	return raw
}

func searchDuckDuckGo(ctx context.Context, client *http.Client, baseURL, query string, maxResults int) ([]searchHit, error) {
	form := url.Values{}
	form.Set("q", query)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; "+buildinfo.UserAgent()+")")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("duckduckgo HTTP %d", resp.StatusCode)
	}
	page := string(body)
	links := ddgLinkRe.FindAllStringSubmatch(page, maxResults)
	snippets := ddgSnippetRe.FindAllStringSubmatch(page, maxResults)
	hits := make([]searchHit, 0, len(links))
	for i, m := range links {
		href := unwrapDuckDuckGoURL(m[1])
		title := stripHTMLTags(m[2])
		if href == "" || title == "" {
			continue
		}
		var snippet string
		if i < len(snippets) {
			snippet = stripHTMLTags(snippets[i][1])
		}
		hits = append(hits, searchHit{Title: title, URL: href, Snippet: snippet})
		if len(hits) >= maxResults {
			break
		}
	}
	return hits, nil
}
