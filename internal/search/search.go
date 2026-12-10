// Package search defines Acentric's fallback web search contracts and provides
// an HTTP client supporting Exa, Tavily, and Brave search backends.
//
// Architectural Law (enforced by tools/lint):
// internal/search is an independent module and may import ONLY Go stdlib,
// internal/protocol, and internal/kit.
package search

import "context"

// Result is one normalized result returned by a fallback search provider.
type Result struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// Client executes fallback web search queries (exa, tavily, brave).
type Client interface {
	Search(ctx context.Context, provider string, apiKey string, query string) ([]Result, error)
}
