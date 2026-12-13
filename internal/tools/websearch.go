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
	if baseURL != "" {
		u, parseErr := url.Parse(baseURL)
		if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", fmt.Errorf("websearch (%s): baseUrl must be an http(s) URL with a host", provider)
		}
	}
	client := &http.Client{
		Timeout: 20 * time.Second,
		// Do not forward search API credentials across HTTP redirects.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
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
