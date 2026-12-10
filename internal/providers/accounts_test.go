package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type memoryAccountStore struct {
	mu       sync.Mutex
	accounts map[string]AccountRecord
	refs     map[string]int
	logs     map[string]map[string][]json.RawMessage
}

func newMemoryAccountStore() *memoryAccountStore {
	return &memoryAccountStore{
		accounts: make(map[string]AccountRecord),
		refs:     make(map[string]int),
		logs:     make(map[string]map[string][]json.RawMessage),
	}
}

func (m *memoryAccountStore) CreateAccount(_ context.Context, acc AccountRecord) (AccountRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.accounts {
		if existing.Name == acc.Name {
			return AccountRecord{}, kit.ErrNameTaken
		}
	}
	hasProvider := false
	for _, existing := range m.accounts {
		if existing.Provider == acc.Provider {
			hasProvider = true
			break
		}
	}
	if !hasProvider {
		acc.Default = true
	}
	if acc.Default {
		for id, existing := range m.accounts {
			if existing.Provider == acc.Provider {
				existing.Default = false
				m.accounts[id] = existing
			}
		}
	}
	m.accounts[acc.ID] = acc
	return acc, nil
}

func (m *memoryAccountStore) GetAccount(_ context.Context, id string) (*AccountRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.accounts[id]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (m *memoryAccountStore) GetAccountByName(_ context.Context, name string) (*AccountRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.accounts {
		if rec.Name == name {
			cp := rec
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryAccountStore) ListAccounts(_ context.Context, provider string, limit int, _ string) ([]AccountRecord, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []AccountRecord
	for _, rec := range m.accounts {
		if provider == "" || rec.Provider == provider {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil, nil
}

func (m *memoryAccountStore) UpdateAccount(_ context.Context, acc AccountRecord) (AccountRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accounts[acc.ID]; !ok {
		return AccountRecord{}, kit.ErrNotFound
	}
	if acc.Default {
		for id, existing := range m.accounts {
			if existing.Provider == acc.Provider && id != acc.ID {
				existing.Default = false
				m.accounts[id] = existing
			}
		}
	}
	m.accounts[acc.ID] = acc
	return acc, nil
}

func (m *memoryAccountStore) DeleteAccount(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accounts[id]; !ok {
		return kit.ErrNotFound
	}
	delete(m.accounts, id)
	return nil
}

func (m *memoryAccountStore) CountAccountActors(_ context.Context, accountID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refs[accountID], nil
}

func (m *memoryAccountStore) ReadSessionLog(_ context.Context, actorID, stream string) ([]json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]json.RawMessage{}, m.logs[actorID][stream]...)
	return out, nil
}

func (m *memoryAccountStore) AppendSessionLog(_ context.Context, actorID, stream string, entries []json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logs[actorID] == nil {
		m.logs[actorID] = make(map[string][]json.RawMessage)
	}
	m.logs[actorID][stream] = append(m.logs[actorID][stream], entries...)
	return nil
}

func (m *memoryAccountStore) ReplaceSessionLog(_ context.Context, actorID, stream string, entries []json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logs[actorID] == nil {
		m.logs[actorID] = make(map[string][]json.RawMessage)
	}
	m.logs[actorID][stream] = append([]json.RawMessage{}, entries...)
	return nil
}

func (m *memoryAccountStore) SessionLogStreams(_ context.Context, actorID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var streams []string
	for k := range m.logs[actorID] {
		streams = append(streams, k)
	}
	sort.Strings(streams)
	return streams, nil
}

func (m *memoryAccountStore) ClearSessionLog(_ context.Context, actorID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.logs, actorID)
	return nil
}

type stubProvider struct {
	spec      protocol.Provider
	closed    bool
	abandoned []string
	ended     [][]byte
	reauthed  bool
}

func (p *stubProvider) Describe() protocol.Provider { return p.spec }
func (p *stubProvider) Close() error                { p.closed = true; return nil }
func (p *stubProvider) VerifyAPIKey(_ context.Context, key protocol.Secret, _ string) error {
	if key.Expose() == "bad-key" {
		return &ProviderError{Kind: protocol.FailureAuth, Message: "rejected"}
	}
	return nil
}
func (p *stubProvider) StartSignIn(_ context.Context) (PendingSignInData, error) {
	return PendingSignInData{Flow: protocol.SignInFlowCode, URL: "https://auth.example/start", State: "state-1"}, nil
}
func (p *stubProvider) StartSignInAgain(_ context.Context, _ []byte) (PendingSignInData, error) {
	p.reauthed = true
	return PendingSignInData{Flow: protocol.SignInFlowCode, URL: "https://auth.example/reauth", State: "state-reauth"}, nil
}
func (p *stubProvider) CompleteSignIn(_ context.Context, _ string, req protocol.CompleteSignInRequest) (SignInCredential, error) {
	if req.Code == "retry-me" {
		return SignInCredential{}, &ProviderError{Kind: protocol.FailureInvalidRequest, Message: "try again", Recoverable: true}
	}
	email := "user@example.com"
	return SignInCredential{Kind: protocol.CredentialAccessToken, Payload: []byte(`{"accessToken":"tok"}`), Email: &email}, nil
}
func (p *stubProvider) AbandonSignIn(_ context.Context, state string) error {
	p.abandoned = append(p.abandoned, state)
	return nil
}
func (p *stubProvider) EndAccount(_ context.Context, cred []byte) error {
	p.ended = append(p.ended, append([]byte(nil), cred...))
	return nil
}
func (p *stubProvider) Generate(_ context.Context, _ GenerateRequest) (GenerateResult, error) {
	return GenerateResult{StopReason: StopEnd}, nil
}
func (p *stubProvider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	return protocol.AssistantView{}
}
func (p *stubProvider) Encode(_ protocol.AssistantView, model string) protocol.AssistantMessage {
	return protocol.AssistantMessage{Provider: p.spec.ID, Model: model}
}
func (p *stubProvider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	return msg
}

func TestRegistryAccountsSignInAndSessionLog(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x33}, 32))
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}

	apiProv := &stubProvider{spec: protocol.Provider{
		ID:   "acme",
		Name: "Acme API",
		Auth: protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: true},
	}}
	planProv := &stubProvider{spec: protocol.Provider{
		ID:   "acme-plan",
		Name: "Acme Plan",
		Plan: true,
		Auth: protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn},
	}}

	reg := NewRegistry(planProv, apiProv)
	specs := reg.ListSpecs()
	if len(specs) != 2 || specs[0].ID != "acme" || specs[1].ID != "acme-plan" {
		t.Fatalf("ListSpecs not sorted: %+v", specs)
	}

	// ValidateProviderStorage allows plans on SQLite and rejects them on Postgres.
	if err := ValidateProviderStorage(kit.StorageSQLite, specs); err != nil {
		t.Fatalf("SQLite plan validation failed: %v", err)
	}
	if err := ValidateProviderStorage(kit.StoragePostgres, specs); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("Postgres plan validation err = %v, want ErrInvalidRequest", err)
	}

	store := newMemoryAccountStore()
	svc := NewAccountService(store, sealer, reg, store, func() time.Time { return now })
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// Bad API key is rejected before saving.
	if _, err := svc.CreateAccount(ctx, owner, protocol.CreateAccountRequest{
		Provider: "acme", Name: "bad", APIKey: "bad-key",
	}); !errors.Is(err, kit.ErrProviderFailed) {
		t.Fatalf("bad key err = %v, want ErrProviderFailed", err)
	}

	// Valid API key account with custom baseUrl succeeds and becomes default.
	customURL := "https://proxy.example/v1/"
	acc, err := svc.CreateAccount(ctx, owner, protocol.CreateAccountRequest{
		Provider: "acme", Name: "primary", APIKey: "good-key", BaseURL: &customURL,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if !acc.Default || acc.BaseURL == nil || *acc.BaseURL != "https://proxy.example/v1" {
		t.Fatalf("unexpected created account: %+v", acc)
	}

	// Active actor reference blocks deletion with ErrConflict.
	store.refs[acc.ID] = 2
	if err := svc.DeleteAccount(ctx, owner, acc.ID); !errors.Is(err, kit.ErrConflict) {
		t.Fatalf("delete in-use account err = %v, want ErrConflict", err)
	}
	store.refs[acc.ID] = 0
	if err := svc.DeleteAccount(ctx, owner, acc.ID); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}

	// Interactive sign-in: recoverable error preserves pending sign-in, then completion succeeds.
	si, err := svc.StartSignIn(ctx, owner, protocol.StartSignInRequest{
		Provider: "acme-plan", Name: "my-plan",
	})
	if err != nil {
		t.Fatalf("StartSignIn: %v", err)
	}
	if _, err := svc.CompleteSignIn(ctx, owner, si.ID, protocol.CompleteSignInRequest{Code: "retry-me"}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("recoverable sign-in err = %v, want ErrInvalidRequest", err)
	}
	planAcc, err := svc.CompleteSignIn(ctx, owner, si.ID, protocol.CompleteSignInRequest{Code: "good-code"})
	if err != nil || planAcc.SignIn == nil || *planAcc.SignIn.Email != "user@example.com" {
		t.Fatalf("CompleteSignIn = (%+v, %v)", planAcc, err)
	}

	// Re-auth invokes SignInReauthProvider; cancelling notifies AbandonSignIn.
	reauthSI, err := svc.StartSignIn(ctx, owner, protocol.StartSignInRequest{Account: planAcc.ID})
	if err != nil || !planProv.reauthed {
		t.Fatalf("re-auth StartSignIn = (%+v, %v), reauthed=%v", reauthSI, err, planProv.reauthed)
	}
	if err := svc.CancelSignIn(ctx, owner, reauthSI.ID); err != nil {
		t.Fatalf("CancelSignIn: %v", err)
	}
	if len(planProv.abandoned) != 1 || planProv.abandoned[0] != "state-reauth" {
		t.Fatalf("expected AbandonSignIn(state-reauth), got %v", planProv.abandoned)
	}

	// Deleting a sign-in account opens its sealed credential and calls EndAccount.
	if err := svc.DeleteAccount(ctx, owner, planAcc.ID); err != nil {
		t.Fatalf("DeleteAccount(plan): %v", err)
	}
	if len(planProv.ended) != 1 || string(planProv.ended[0]) != `{"accessToken":"tok"}` {
		t.Fatalf("expected EndAccount with unsealed payload, got %q", planProv.ended)
	}

	// ActorSessionLog isolates streams per actor.
	logA := ActorSessionLog(store, "act_a")
	if err := logA.Append(ctx, "main", []json.RawMessage{json.RawMessage(`{"step":1}`)}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	entries, err := logA.Read(ctx, "main")
	if err != nil || len(entries) != 1 || string(entries[0]) != `{"step":1}` {
		t.Fatalf("Read = (%v, %v)", entries, err)
	}
	if err := logA.Clear(ctx); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if streams, _ := logA.Streams(ctx); len(streams) != 0 {
		t.Fatalf("expected empty streams after clear, got %v", streams)
	}

	// Registry.Close invokes ProviderCloser on every registered provider.
	reg.Close()
	if !apiProv.closed || !planProv.closed {
		t.Fatal("expected Registry.Close to close all providers")
	}
}

type blockingSignInProvider struct {
	stubProvider
	started chan struct{}
	release chan struct{}
}

func (b *blockingSignInProvider) CompleteSignIn(ctx context.Context, state string, req protocol.CompleteSignInRequest) (SignInCredential, error) {
	close(b.started)
	<-b.release
	return b.stubProvider.CompleteSignIn(ctx, state, req)
}

type auditLog struct {
	mu      sync.Mutex
	actions []string
}

func (a *auditLog) RecordAudit(_ context.Context, _ protocol.Principal, action, _, _, _ string, _ map[string]any) {
	a.mu.Lock()
	a.actions = append(a.actions, action)
	a.mu.Unlock()
}

func TestCompleteSignInConcurrencyAuditAndAPIKeyTrim(t *testing.T) {
	ctx := context.Background()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x44}, 32))
	apiProv := &stubProvider{spec: protocol.Provider{
		ID: "acme", Auth: protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey},
	}}
	planProv := &blockingSignInProvider{
		stubProvider: stubProvider{spec: protocol.Provider{
			ID: "acme-plan", Plan: true, Auth: protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn},
		}},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	store := newMemoryAccountStore()
	audit := &auditLog{}
	svc := NewAccountService(store, sealer, NewRegistry(apiProv, planProv), store, time.Now)
	svc.SetAudit(audit)
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// Leading/trailing whitespace around API key is trimmed before verify & seal.
	acc, err := svc.CreateAccount(ctx, owner, protocol.CreateAccountRequest{
		Provider: "acme", Name: "trimmed", APIKey: "  good-key\n ",
	})
	if err != nil {
		t.Fatalf("CreateAccount(trimmed): %v", err)
	}
	rec, _ := store.GetAccount(ctx, acc.ID)
	opened, err := svc.openAPIKey(rec.SealedCredential)
	if err != nil || opened != "good-key" {
		t.Fatalf("sealed key = %q, err=%v, want good-key", opened, err)
	}

	// Concurrent CompleteSignIn for the same pending sign-in returns ErrConflict.
	si, err := svc.StartSignIn(ctx, owner, protocol.StartSignInRequest{Provider: "acme-plan", Name: "plan1"})
	if err != nil {
		t.Fatalf("StartSignIn: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := svc.CompleteSignIn(ctx, owner, si.ID, protocol.CompleteSignInRequest{Code: "ok"})
		done <- err
	}()
	<-planProv.started
	if _, err := svc.CompleteSignIn(ctx, owner, si.ID, protocol.CompleteSignInRequest{Code: "ok"}); !errors.Is(err, kit.ErrConflict) {
		t.Fatalf("concurrent CompleteSignIn err = %v, want ErrConflict", err)
	}
	close(planProv.release)
	if err := <-done; err != nil {
		t.Fatalf("first CompleteSignIn failed: %v", err)
	}
	// Audit recorded both account.create events (API key + sign-in).
	if len(audit.actions) != 2 || audit.actions[0] != "account.create" || audit.actions[1] != "account.create" {
		t.Fatalf("unexpected audit actions: %v", audit.actions)
	}
}
