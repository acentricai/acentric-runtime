package search

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

const (
	defaultExaURL          = "https://api.exa.ai/search"
	defaultTavilyURL       = "https://api.tavily.com/search"
	defaultBraveURL        = "https://api.search.brave.com/res/v1/web/search"
	maxSearchResponseBytes = 4 << 20
	maxErrorBodyBytes      = 512
)

type exaRequest struct {
	Query      string      `json:"query"`
	NumResults int         `json:"numResults"`
	Contents   exaContents `json:"contents"`
}

type exaContents struct {
	Text bool `json:"text"`
}

type tavilyRequest struct {
	APIKey     string `json:"api_key"`
	Query      string `json:"query"`
	MaxResults int    `json:"max_results"`
}

// HTTPClient implements Client across Exa, Tavily, and Brave.
type HTTPClient struct {
	httpClient *http.Client
	exaURL     string
	tavilyURL  string
	braveURL   string
}

var _ Client = (*HTTPClient)(nil)

// NewClient constructs a fallback search HTTPClient.
func NewClient(httpClient *http.Client) *HTTPClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &HTTPClient{
		httpClient: httpClient,
		exaURL:     defaultExaURL,
		tavilyURL:  defaultTavilyURL,
		braveURL:   defaultBraveURL,
	}
}

func (c *HTTPClient) Search(ctx context.Context, provider, apiKey, query string) ([]Result, error) {
	switch provider {
	case "exa":
		return c.searchExa(ctx, apiKey, query)
	case "tavily":
		return c.searchTavily(ctx, apiKey, query)
	case "brave":
		return c.searchBrave(ctx, apiKey, query)
	default:
		return nil, fmt.Errorf("unsupported search provider %q", provider)
	}
}

func (c *HTTPClient) searchExa(ctx context.Context, apiKey, query string) ([]Result, error) {
	body, err := json.Marshal(exaRequest{Query: query, NumResults: 5, Contents: exaContents{Text: true}})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.exaURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	raw, err := c.do(req)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			Title string `json:"title"`
			URL   string `json:"url"`
			Text  string `json:"text"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]Result, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		out = append(out, Result{Title: r.Title, URL: r.URL, Snippet: r.Text})
	}
	return out, nil
}

func (c *HTTPClient) searchTavily(ctx context.Context, apiKey, query string) ([]Result, error) {
	body, err := json.Marshal(tavilyRequest{APIKey: apiKey, Query: query, MaxResults: 5})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tavilyURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	raw, err := c.do(req)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]Result, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		out = append(out, Result{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return out, nil
}

func (c *HTTPClient) searchBrave(ctx context.Context, apiKey, query string) ([]Result, error) {
	endpoint := c.braveURL + "?count=5&q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", apiKey)
	raw, err := c.do(req)
	if err != nil {
		return nil, err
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
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]Result, 0, len(parsed.Web.Results))
	for _, r := range parsed.Web.Results {
		out = append(out, Result{Title: r.Title, URL: r.URL, Snippet: r.Description})
	}
	return out, nil
}

func (c *HTTPClient) do(req *http.Request) ([]byte, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSearchResponseBytes {
		return nil, fmt.Errorf("search response exceeded %d bytes", maxSearchResponseBytes)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: search HTTP %d: %s", kit.ErrSearchKeyRejected, resp.StatusCode, truncateErrorBody(raw))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("search HTTP %d: %s", resp.StatusCode, truncateErrorBody(raw))
	}
	return raw, nil
}

func truncateErrorBody(b []byte) string {
	if len(b) <= maxErrorBodyBytes {
		return string(b)
	}
	return string(b[:maxErrorBodyBytes]) + "...(truncated)"
}
