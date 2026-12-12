package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const WebSearchTool = "websearch"

// WebSearchConfig configures the optional websearch backend.
// Provider may be "brave", "tavily", or "searxng". If empty, environment
// variables (BRAVE_API_KEY, TAVILY_API_KEY, SEARXNG_URL) are checked.
type WebSearchConfig struct {
	Provider string `json:"provider,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
	BaseURL  string `json:"baseUrl,omitempty"`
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

func resolveWebSearchConfig(cfg *WebSearchConfig) (provider, apiKey, baseURL string) {
	if cfg != nil {
		provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
		apiKey = strings.TrimSpace(cfg.APIKey)
		if strings.HasPrefix(apiKey, "$") {
			apiKey = os.Getenv(strings.TrimPrefix(apiKey, "$"))
		}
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
		return "", fmt.Errorf("websearch is not configured: set webSearch in config.json or one of BRAVE_API_KEY, TAVILY_API_KEY, SEARXNG_URL")
	}
	client := &http.Client{Timeout: 20 * time.Second}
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
	default:
		return "", fmt.Errorf("unsupported websearch provider %q (supported: brave, tavily, searxng)", provider)
	}
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return fmt.Sprintf("No results found for %q.", query), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Search results for %q (%s):\n\n", query, provider)
	for i, h := range hits {
		fmt.Fprintf(&b, "%d. [%s](%s)\n", i+1, h.Title, h.URL)
		if h.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", strings.Join(strings.Fields(h.Snippet), " "))
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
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
		return nil, fmt.Errorf("brave search HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parse brave response: %w", err)
	}
	hits := make([]searchHit, 0, len(parsed.Web.Results))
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
		return nil, fmt.Errorf("tavily search HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parse tavily response: %w", err)
	}
	hits := make([]searchHit, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		hits = append(hits, searchHit{Title: r.Title, URL: r.URL, Snippet: r.Content})
		if len(hits) >= maxResults {
			break
		}
	}
	return hits, nil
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
		return nil, fmt.Errorf("searxng HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parse searxng response: %w", err)
	}
	hits := make([]searchHit, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		hits = append(hits, searchHit{Title: r.Title, URL: r.URL, Snippet: r.Content})
		if len(hits) >= maxResults {
			break
		}
	}
	return hits, nil
}
