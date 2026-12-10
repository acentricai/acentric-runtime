package search

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

func TestHTTPClientProvidersAndKeyRejection(t *testing.T) {
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exa":
			if r.Header.Get("x-api-key") != "exa-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var body exaRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Contents.Text.MaxCharacters != maxExaSnippetChars {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"title": "Exa Hit", "url": "https://exa.example", "text": "exa snippet"},
				},
			})
		case "/tavily":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["api_key"] != "tavily-key" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"title": "Tavily Hit", "url": "https://tavily.example", "content": "tavily snippet"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &HTTPClient{
		httpClient: srv.Client(),
		exaURL:     srv.URL + "/exa",
		tavilyURL:  srv.URL + "/tavily",
	}

	cases := []struct {
		provider string
		key      string
		query    string
		want     Result
	}{
		{"exa", "exa-key", "go", Result{Title: "Exa Hit", URL: "https://exa.example", Snippet: "exa snippet"}},
		{"tavily", "tavily-key", "go", Result{Title: "Tavily Hit", URL: "https://tavily.example", Snippet: "tavily snippet"}},
	}

	for _, tc := range cases {
		res, err := client.Search(ctx, tc.provider, tc.key, tc.query)
		if err != nil {
			t.Fatalf("Search(%s): %v", tc.provider, err)
		}
		if len(res) != 1 || res[0] != tc.want {
			t.Fatalf("Search(%s) = %+v, want [%+v]", tc.provider, res, tc.want)
		}
	}

	// 401 and 403 map to kit.ErrSearchKeyRejected.
	if _, err := client.Search(ctx, "exa", "bad", "q"); !errors.Is(err, kit.ErrSearchKeyRejected) {
		t.Fatalf("exa bad key err = %v, want kit.ErrSearchKeyRejected", err)
	}
	if _, err := client.Search(ctx, "tavily", "bad", "q"); !errors.Is(err, kit.ErrSearchKeyRejected) {
		t.Fatalf("tavily bad key err = %v, want kit.ErrSearchKeyRejected", err)
	}

	// Unsupported provider (including removed brave) fails cleanly.
	for _, bad := range []string{"unknown", "brave"} {
		if _, err := client.Search(ctx, bad, "k", "q"); err == nil {
			t.Fatalf("expected error for unsupported search provider %q", bad)
		}
	}

	// Upstream 5xx must not wrap ErrSearchKeyRejected and must truncate huge error bodies.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(strings.Repeat("e", 2048)))
	}))
	defer errSrv.Close()
	errClient := &HTTPClient{httpClient: errSrv.Client(), exaURL: errSrv.URL}
	_, err := errClient.Search(ctx, "exa", "k", "q")
	if err == nil || errors.Is(err, kit.ErrSearchKeyRejected) || !strings.Contains(err.Error(), "...(truncated)") {
		t.Fatalf("unexpected 503 error: %v", err)
	}
}
