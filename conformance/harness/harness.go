// Package harness boots an isolated, real in-process Acentric runtime for black-box
// conformance tests. Tests interact strictly over HTTP/SSE/WS and internal/protocol types.
package harness

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/server"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

// Sealer exposes authenticated encryption verification to black-box conformance tests.
type Sealer interface {
	Seal(plaintext []byte) ([]byte, error)
	Open(ciphertext []byte) ([]byte, error)
}

// NewSealer constructs the runtime's AES-256-GCM sealer for conformance verification.
func NewSealer(key []byte) (Sealer, error) {
	return core.NewAESGCMSealer(key)
}

// Runtime represents an isolated black-box test instance of acentric-server backed by
// real in-memory SQLite and a deterministic controllable clock.
type Runtime struct {
	BaseURL    string
	Client     *http.Client
	SetupToken string

	ts    *httptest.Server
	store *sqlite.Store

	clockMu sync.Mutex
	now     time.Time
}

// Start creates and starts a fresh isolated Runtime and registers automatic cleanup on t.
func Start(t *testing.T) *Runtime {
	t.Helper()

	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	rt := &Runtime{
		store: store,
		now:   time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
	}

	authSvc, setupToken, err := core.NewAuthService(store, "", rt.Now)
	if err != nil {
		t.Fatalf("init auth service: %v", err)
	}

	ts := httptest.NewServer(server.New(server.Deps{Auth: authSvc}))
	t.Cleanup(ts.Close)

	rt.BaseURL = ts.URL
	rt.SetupToken = setupToken
	rt.ts = ts
	rt.Client = rt.NewClient(t)
	return rt
}

// NewClient creates a fresh HTTP client with its own cookie jar (simulating a separate browser/caller).
func (r *Runtime) NewClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create cookiejar: %v", err)
	}
	return &http.Client{Jar: jar}
}

// Now returns the runtime's current deterministic clock time.
func (r *Runtime) Now() time.Time {
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	return r.now
}

// Advance moves the runtime's deterministic clock forward by d.
func (r *Runtime) Advance(d time.Duration) {
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	r.now = r.now.Add(d)
}

// Spec binds a test to a stable clause ID in specs/*.md (verified by tools/lint).
func Spec(t *testing.T, clauseID string) {
	t.Helper()
	t.Logf("SPEC %s", clauseID)
}

// GetJSON performs an unauthenticated or cookie-authenticated GET using r.Client.
func (r *Runtime) GetJSON(t *testing.T, path string, out any) *http.Response {
	t.Helper()
	return r.DoJSON(t, r.Client, http.MethodGet, path, nil, "", out)
}

// DoJSON sends an HTTP request with optional JSON body and optional Bearer token,
// decoding any JSON response into out (when out != nil).
func (r *Runtime) DoJSON(t *testing.T, client *http.Client, method, path string, body any, bearer string, out any) *http.Response {
	t.Helper()
	if client == nil {
		client = r.Client
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, r.BaseURL+path, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			t.Fatalf("decode JSON from %s %s (status %d, body=%q): %v", method, path, resp.StatusCode, string(respBytes), err)
		}
	}
	return resp
}

// SetupOwner runs POST /v1/setup on r.Client and asserts 201 Created.
func (r *Runtime) SetupOwner(t *testing.T, email, password string) protocol.AuthResponse {
	t.Helper()
	var res protocol.AuthResponse
	resp := r.DoJSON(t, r.Client, http.MethodPost, "/v1/setup", protocol.SetupRequest{
		Token:    r.SetupToken,
		Email:    email,
		Password: password,
	}, "", &res)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("SetupOwner expected 201, got %d", resp.StatusCode)
	}
	return res
}
