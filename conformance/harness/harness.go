// Package harness boots an isolated, real in-process Acentric runtime for black-box
// conformance tests. Tests interact strictly over HTTP/SSE/WS and internal/protocol types.
package harness

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/server"
)

// Runtime represents an isolated black-box test instance of acentric-server.
type Runtime struct {
	BaseURL string
	Client  *http.Client
	ts      *httptest.Server
}

// Start creates and starts a fresh isolated Runtime and registers automatic cleanup on t.
func Start(t *testing.T) *Runtime {
	t.Helper()
	ts := httptest.NewServer(server.New())
	t.Cleanup(ts.Close)
	return &Runtime{
		BaseURL: ts.URL,
		Client:  ts.Client(),
		ts:      ts,
	}
}

// Spec binds a test to a stable clause ID in specs/*.md (verified by tools/lint).
func Spec(t *testing.T, clauseID string) {
	t.Helper()
	t.Logf("SPEC %s", clauseID)
}

// GetJSON performs a GET request and decodes the JSON response into out.
func (r *Runtime) GetJSON(t *testing.T, path string, out any) *http.Response {
	t.Helper()
	resp, err := r.Client.Get(r.BaseURL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s: %v", path, err)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("decode JSON from %s (status %d, body=%q): %v", path, resp.StatusCode, string(body), err)
		}
	}
	return resp
}
