// Package harness boots an isolated, real in-process Acentric runtime for black-box
// conformance tests. Tests interact strictly over HTTP/SSE/WS and internal/protocol types.
package harness

import (
	"bytes"
	"context"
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
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
	"github.com/acentricai/acentric-runtime/internal/provider/fake"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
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

// ProviderError exposes normalized failure details to black-box conformance tests.
type ProviderError struct {
	Kind         protocol.FailureKind
	Message      string
	Retryable    bool
	RetryAfterMs int64
}

// GenerateTurnResult holds the outcome of a direct provider Generate call in conformance tests.
type GenerateTurnResult struct {
	Message protocol.AssistantMessage
	Usage   protocol.Usage
}

// ToolDef describes a tool passed into ProviderGenerate.
type ToolDef struct {
	Name        string
	Description string
	Schema      map[string]any
}

// TurnMessage describes a conversation message passed into ProviderGenerate.
type TurnMessage struct {
	Role       string
	Text       string
	ToolCallID string
	Assistant  *protocol.AssistantMessage
}

// GenerateParams configures a direct ModelProvider.Generate check.
type GenerateParams struct {
	Provider     string
	APIKey       string
	BaseURL      string
	Model        string
	SystemPrompt string
	Messages     []TurnMessage
	Tools        []ToolDef
	Reasoning    protocol.Reasoning
	WebSearch    bool
}

type actorRefOverride struct {
	mu     sync.Mutex
	counts map[string]int
}

func (a *actorRefOverride) CountAccountActors(_ context.Context, accountID string) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.counts[accountID], nil
}

func (a *actorRefOverride) Set(accountID string, count int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.counts[accountID] = count
}

// Runtime represents an isolated black-box test instance of acentric-server backed by
// real in-memory SQLite and a deterministic controllable clock.
type Runtime struct {
	BaseURL    string
	Client     *http.Client
	SetupToken string

	ts         *httptest.Server
	store      *sqlite.Store
	registry   *core.ProviderRegistry
	fakeAPI    *fake.Provider
	fakeStrict *fake.Provider
	fakePlan   *fake.Provider
	actorRefs  *actorRefOverride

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

	sealer, err := core.NewAESGCMSealer(bytes.Repeat([]byte{0x11}, 32))
	if err != nil {
		t.Fatalf("init sealer: %v", err)
	}

	rt := &Runtime{
		store:     store,
		now:       time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		actorRefs: &actorRefOverride{counts: make(map[string]int)},
	}

	rt.fakeAPI = fake.NewAPIKeyProvider("fake", true, rt.Now)
	rt.fakeStrict = fake.NewAPIKeyProvider("fake-strict", false, rt.Now)
	rt.fakePlan = fake.NewSignInProvider("fake-plan", protocol.SignInFlowCode, rt.Now)

	rt.registry = core.NewProviderRegistry(
		anthropic.New(nil),
		openai.New(nil),
		rt.fakeAPI,
		rt.fakeStrict,
		rt.fakePlan,
	)

	authSvc, setupToken, err := core.NewAuthService(store, "", rt.Now)
	if err != nil {
		t.Fatalf("init auth service: %v", err)
	}
	accountSvc := core.NewAccountService(store, sealer, rt.registry, rt.actorRefs, rt.Now)

	ts := httptest.NewServer(server.New(server.Deps{
		Auth:     authSvc,
		Accounts: accountSvc,
	}))
	t.Cleanup(ts.Close)

	rt.BaseURL = ts.URL
	rt.SetupToken = setupToken
	rt.ts = ts
	rt.Client = rt.NewClient(t)
	return rt
}

// SetAccountActors sets the simulated active actor count referencing accountID.
func (r *Runtime) SetAccountActors(accountID string, count int) {
	r.actorRefs.Set(accountID, count)
}

// FakeVerifyCalls returns the number of times VerifyAPIKey ran on the "fake" provider.
func (r *Runtime) FakeVerifyCalls() int { return r.fakeAPI.VerifyCalls() }

// FakePlanAbandoned returns the number of abandoned sign-ins on "fake-plan".
func (r *Runtime) FakePlanAbandoned() int { return r.fakePlan.AbandonedCount() }

// FakePlanEnded returns the number of ended accounts on "fake-plan".
func (r *Runtime) FakePlanEnded() int { return r.fakePlan.EndedCount() }

// ProviderGenerate invokes a registered ModelProvider's Generate method directly for contract verification.
func (r *Runtime) ProviderGenerate(t *testing.T, p GenerateParams) (GenerateTurnResult, *ProviderError) {
	t.Helper()
	prov, ok := r.registry.Get(p.Provider)
	if !ok {
		t.Fatalf("provider %q not registered", p.Provider)
	}
	msgs := make([]core.ConversationMessage, 0, len(p.Messages))
	for _, m := range p.Messages {
		msgs = append(msgs, core.ConversationMessage{
			Role:       m.Role,
			Text:       m.Text,
			ToolCallID: m.ToolCallID,
			Assistant:  m.Assistant,
		})
	}
	tools := make([]core.ToolSpec, 0, len(p.Tools))
	for _, td := range p.Tools {
		tools = append(tools, core.ToolSpec{
			Name:        td.Name,
			Description: td.Description,
			Schema:      td.Schema,
		})
	}
	res, err := prov.Generate(context.Background(), core.GenerateRequest{
		Credential:   protocol.NewSecret(p.APIKey),
		BaseURL:      p.BaseURL,
		Model:        p.Model,
		SystemPrompt: p.SystemPrompt,
		Messages:     msgs,
		Tools:        tools,
		Reasoning:    p.Reasoning,
		WebSearch:    p.WebSearch,
	})
	if err != nil {
		if pe, ok := err.(*core.ProviderError); ok {
			return GenerateTurnResult{}, &ProviderError{
				Kind:         pe.Kind,
				Message:      pe.Message,
				Retryable:    pe.Retryable,
				RetryAfterMs: pe.RetryAfterMs,
			}
		}
		t.Fatalf("unexpected non-ProviderError from %s: %v", p.Provider, err)
	}
	return GenerateTurnResult{Message: res.Message, Usage: res.Usage}, nil
}

// ProviderRead invokes Read on the named provider.
func (r *Runtime) ProviderRead(t *testing.T, providerID string, msg protocol.AssistantMessage) protocol.AssistantView {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	return prov.Read(msg)
}

// ProviderEncode invokes Encode on the named provider.
func (r *Runtime) ProviderEncode(t *testing.T, providerID string, view protocol.AssistantView, model string) protocol.AssistantMessage {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	return prov.Encode(view, model)
}

// ProviderWithoutReasoning invokes WithoutReasoning on the named provider.
func (r *Runtime) ProviderWithoutReasoning(t *testing.T, providerID string, msg protocol.AssistantMessage) protocol.AssistantMessage {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	return prov.WithoutReasoning(msg)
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
