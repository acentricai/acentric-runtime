package auth

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// memoryStore is a minimal in-memory auth.Store for fast, isolated module tests.
type memoryStore struct {
	mu           sync.Mutex
	owner        *OwnerRecord
	sessions     map[string]SessionRecord
	keys         map[string]APIKeyRecord
	sessionTouch int
	keyTouch     int
}

func newMemoryStore() *memoryStore {
	return &memoryStore{
		sessions: make(map[string]SessionRecord),
		keys:     make(map[string]APIKeyRecord),
	}
}

func (m *memoryStore) GetOwner(_ context.Context) (*OwnerRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owner == nil {
		return nil, kit.ErrNotFound
	}
	cp := *m.owner
	return &cp, nil
}

func (m *memoryStore) CreateOwner(_ context.Context, owner OwnerRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owner != nil {
		return kit.ErrConflict
	}
	cp := owner
	m.owner = &cp
	return nil
}

func (m *memoryStore) UpdateOwnerPassword(_ context.Context, passwordHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owner == nil {
		return kit.ErrNotFound
	}
	m.owner.PasswordHash = passwordHash
	return nil
}

func (m *memoryStore) CreateSession(_ context.Context, session SessionRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[session.ID] = session
	return nil
}

func (m *memoryStore) GetSessionByTokenHash(_ context.Context, tokenHash string) (*SessionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.TokenHash == tokenHash {
			cp := s
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryStore) TouchSession(_ context.Context, id string, usedAt int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionTouch++
	if s, ok := m.sessions[id]; ok {
		v := usedAt
		s.LastUsedAt = &v
		m.sessions[id] = s
	}
	return nil
}

func (m *memoryStore) ListSessions(_ context.Context, now int64) ([]SessionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SessionRecord
	for _, s := range m.sessions {
		if s.ExpiresAt > now {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (m *memoryStore) DeleteSession(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[id]; !ok {
		return kit.ErrNotFound
	}
	delete(m.sessions, id)
	return nil
}

func (m *memoryStore) DeleteOtherSessions(_ context.Context, keepID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.sessions {
		if id != keepID {
			delete(m.sessions, id)
		}
	}
	return nil
}

func (m *memoryStore) CreateAPIKey(_ context.Context, key APIKeyRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key.Permissions = slices.Clone(key.Permissions)
	m.keys[key.ID] = key
	return nil
}

func (m *memoryStore) GetAPIKey(_ context.Context, id string) (*APIKeyRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[id]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := k
	cp.Permissions = slices.Clone(k.Permissions)
	return &cp, nil
}

func (m *memoryStore) GetAPIKeyByTokenHash(_ context.Context, tokenHash string) (*APIKeyRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.keys {
		if k.TokenHash == tokenHash {
			cp := k
			cp.Permissions = slices.Clone(k.Permissions)
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryStore) TouchAPIKey(_ context.Context, id string, usedAt int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keyTouch++
	if k, ok := m.keys[id]; ok {
		v := usedAt
		k.LastUsedAt = &v
		m.keys[id] = k
	}
	return nil
}

func (m *memoryStore) ListAPIKeys(_ context.Context, limit int, cursor string) ([]APIKeyRecord, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []APIKeyRecord
	for _, k := range m.keys {
		all = append(all, k)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].CreatedAt != all[j].CreatedAt {
			return all[i].CreatedAt > all[j].CreatedAt
		}
		return all[i].ID > all[j].ID
	})
	start := 0
	if cursor != "" {
		idx, err := strconv.Atoi(cursor)
		if err != nil || idx < 0 || idx > len(all) {
			return nil, nil, kit.ErrInvalidRequest
		}
		start = idx
	}
	end := min(start+limit, len(all))
	page := all[start:end]
	var next *string
	if end < len(all) {
		c := strconv.Itoa(end)
		next = &c
	}
	return page, next, nil
}

func (m *memoryStore) DeleteAPIKey(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.keys[id]; !ok {
		return kit.ErrNotFound
	}
	delete(m.keys, id)
	return nil
}

type auditCapture struct {
	actions []string
}

func (a *auditCapture) RecordAudit(_ context.Context, _ protocol.Principal, action, _, _, _ string, _ map[string]any) {
	a.actions = append(a.actions, action)
}

func TestSetupSignInSessionsAndPasswordChange(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc, setupTok, err := NewService(newMemoryStore(), "", func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if !strings.HasPrefix(setupTok, "setup_") {
		t.Fatalf("setup token = %q, want setup_ prefix", setupTok)
	}

	// Bad setup token is rejected.
	if _, _, err := svc.Setup(ctx, protocol.SetupRequest{
		Token: "wrong", Email: "owner@example.com", Password: "password123",
	}); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("bad token err = %v, want ErrUnauthorized", err)
	}

	// Valid setup succeeds and starts an owner session.
	res, sessTok1, err := svc.Setup(ctx, protocol.SetupRequest{
		Token: setupTok, Email: "Owner@Example.com", Password: "password123",
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if res.Owner.Email != "owner@example.com" || sessTok1 == "" {
		t.Fatalf("unexpected setup response: %+v", res)
	}

	// Second setup is rejected as conflict (token invalidated, owner exists).
	if _, _, err := svc.Setup(ctx, protocol.SetupRequest{
		Token: setupTok, Email: "other@example.com", Password: "password123",
	}); !errors.Is(err, kit.ErrConflict) {
		t.Fatalf("second setup err = %v, want ErrConflict", err)
	}

	p1, err := svc.AuthenticateSession(ctx, sessTok1)
	if err != nil || !p1.IsOwner() || p1.Session != res.Session.ID {
		t.Fatalf("AuthenticateSession #1 = (%+v, %v)", p1, err)
	}

	// Second sign-in creates another session.
	now = now.Add(time.Minute)
	res2, sessTok2, err := svc.SignIn(ctx, protocol.SignInRequest{
		Email: "owner@example.com", Password: "password123",
	})
	if err != nil {
		t.Fatalf("SignIn #2: %v", err)
	}
	p2, err := svc.AuthenticateSession(ctx, sessTok2)
	if err != nil || p2.Session != res2.Session.ID {
		t.Fatalf("AuthenticateSession #2 = (%+v, %v)", p2, err)
	}

	// Changing password from session #2 revokes session #1 and keeps session #2 alive.
	if err := svc.ChangePassword(ctx, p2, protocol.ChangePasswordRequest{
		CurrentPassword: "password123",
		NewPassword:     "newpassword456",
	}); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if _, err := svc.AuthenticateSession(ctx, sessTok1); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("revoked session #1 err = %v, want ErrUnauthorized", err)
	}
	if _, err := svc.AuthenticateSession(ctx, sessTok2); err != nil {
		t.Fatalf("current session #2 should remain valid: %v", err)
	}

	// Session expiry invalidates session #2 after 30 days.
	now = now.Add(31 * 24 * time.Hour)
	if _, err := svc.AuthenticateSession(ctx, sessTok2); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("expired session err = %v, want ErrUnauthorized", err)
	}
}

func TestSignInRateLimiting(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc, setupTok, err := NewService(newMemoryStore(), "tok", func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, _, err := svc.Setup(ctx, protocol.SetupRequest{
		Token: setupTok, Email: "owner@example.com", Password: "correct-password",
	}); err != nil {
		t.Fatalf("Setup: %v", err)
	}

	// Five failures trigger a 30s throttle; the 6th attempt immediately returns ErrRateLimited.
	for i := 0; i < 5; i++ {
		if _, _, err := svc.SignIn(ctx, protocol.SignInRequest{
			Email: "owner@example.com", Password: "wrong",
		}); !errors.Is(err, kit.ErrUnauthorized) {
			t.Fatalf("attempt %d err = %v, want ErrUnauthorized", i+1, err)
		}
	}
	_, _, err = svc.SignIn(ctx, protocol.SignInRequest{
		Email: "owner@example.com", Password: "correct-password",
	})
	if !errors.Is(err, kit.ErrRateLimited) {
		t.Fatalf("6th attempt err = %v, want ErrRateLimited", err)
	}
	var waiter kit.Waiter
	if !errors.As(err, &waiter) || waiter.RetryAfter() != 30*time.Second {
		t.Fatalf("expected 30s RetryAfter, got %v", waiter)
	}

	// After waiting out the throttle, a valid password succeeds and clears the failure counter.
	now = now.Add(31 * time.Second)
	if _, _, err := svc.SignIn(ctx, protocol.SignInRequest{
		Email: "owner@example.com", Password: "correct-password",
	}); err != nil {
		t.Fatalf("SignIn after wait failed: %v", err)
	}
}

func TestAPIKeysAdminKeyAndFirstKey(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc, _, err := NewService(newMemoryStore(), "tok", func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	audit := &auditCapture{}
	svc.SetAudit(audit)

	// FirstKey creates an engine-scoped key when no admin key and no existing keys exist.
	first, err := svc.FirstKey(ctx)
	if err != nil || !strings.HasPrefix(first, "ac_") {
		t.Fatalf("FirstKey = (%q, %v), want ac_ token", first, err)
	}
	// Second FirstKey call is a no-op because a key already exists.
	second, err := svc.FirstKey(ctx)
	if err != nil || second != "" {
		t.Fatalf("second FirstKey = (%q, %v), want empty", second, err)
	}

	// Authenticate the first key and use it to create a scoped agent key.
	p, err := svc.AuthenticateBearer(ctx, first)
	if err != nil || p.Kind != protocol.PrincipalKey || !p.CanEngine(protocol.PermKeysManage) {
		t.Fatalf("AuthenticateBearer(first) = (%+v, %v)", p, err)
	}

	exp := now.Add(time.Hour).UnixMilli()
	created, err := svc.CreateAPIKey(ctx, p, protocol.CreateKeyRequest{
		Name:        "agent-worker",
		Scope:       protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "writer"},
		Permissions: []protocol.Permission{protocol.PermActorsRead},
		ExpiresAt:   &exp,
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if created.Key.Prefix != created.Token[:11] {
		t.Fatalf("prefix %q != token prefix %q", created.Key.Prefix, created.Token[:11])
	}

	// Scoped agent key cannot manage keys.
	workerP, err := svc.AuthenticateBearer(ctx, created.Token)
	if err != nil {
		t.Fatalf("AuthenticateBearer(worker): %v", err)
	}
	if _, err := svc.ListAPIKeys(ctx, workerP, 10, ""); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("scoped key ListAPIKeys err = %v, want ErrForbidden", err)
	}

	// Revoking the key makes it immediately unauthorized and records audit.
	if err := svc.DeleteAPIKey(ctx, p, created.Key.ID); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	if _, err := svc.AuthenticateBearer(ctx, created.Token); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("revoked key err = %v, want ErrUnauthorized", err)
	}

	// Admin key authenticates as AdminKeyID with full engine permissions.
	svc.SetAdminKey("super-admin-secret")
	adminP, err := svc.AuthenticateBearer(ctx, "super-admin-secret")
	if err != nil || adminP.ID != AdminKeyID || !adminP.CanEngine(protocol.PermOpsManage) {
		t.Fatalf("AuthenticateBearer(admin) = (%+v, %v)", adminP, err)
	}

	if len(audit.actions) != 3 || audit.actions[0] != "key.create" || audit.actions[2] != "key.delete" {
		t.Fatalf("unexpected audit actions: %v", audit.actions)
	}
}

func TestHardeningInvariants(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store := newMemoryStore()
	svc, setupTok, err := NewService(store, "tok", func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	_, sessTok, err := svc.Setup(ctx, protocol.SetupRequest{
		Token: setupTok, Email: "owner@example.com", Password: "password123",
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}

	// 1. TouchSession debounce: first auth touches, immediate repeat skips, +31s touches again.
	if _, err := svc.AuthenticateSession(ctx, sessTok); err != nil {
		t.Fatalf("AuthenticateSession #1: %v", err)
	}
	if _, err := svc.AuthenticateSession(ctx, sessTok); err != nil {
		t.Fatalf("AuthenticateSession #2: %v", err)
	}
	if store.sessionTouch != 1 {
		t.Fatalf("sessionTouch = %d, want 1 (debounced)", store.sessionTouch)
	}
	now = now.Add(31 * time.Second)
	if _, err := svc.AuthenticateSession(ctx, sessTok); err != nil {
		t.Fatalf("AuthenticateSession #3: %v", err)
	}
	if store.sessionTouch != 2 {
		t.Fatalf("sessionTouch after 31s = %d, want 2", store.sessionTouch)
	}

	// 2. TouchAPIKey debounce & API key expiry rejection.
	exp := now.Add(2 * time.Minute).UnixMilli()
	created, err := svc.CreateAPIKey(ctx, protocol.Principal{Kind: protocol.PrincipalOwner}, protocol.CreateKeyRequest{
		Name:      "short-lived",
		Scope:     protocol.KeyScope{Kind: protocol.ScopeEngine},
		ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if _, err := svc.AuthenticateBearer(ctx, created.Token); err != nil {
		t.Fatalf("AuthenticateBearer #1: %v", err)
	}
	if _, err := svc.AuthenticateBearer(ctx, created.Token); err != nil {
		t.Fatalf("AuthenticateBearer #2: %v", err)
	}
	if store.keyTouch != 1 {
		t.Fatalf("keyTouch = %d, want 1 (debounced)", store.keyTouch)
	}
	now = now.Add(31 * time.Second)
	if _, err := svc.AuthenticateBearer(ctx, created.Token); err != nil {
		t.Fatalf("AuthenticateBearer #3: %v", err)
	}
	if store.keyTouch != 2 {
		t.Fatalf("keyTouch after 31s = %d, want 2", store.keyTouch)
	}
	now = now.Add(2 * time.Minute)
	if _, err := svc.AuthenticateBearer(ctx, created.Token); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("expired API key err = %v, want ErrUnauthorized", err)
	}

	// 3. Malformed Argon2id parameters return false without panicking.
	for _, bad := range []string{
		"argon2id$0$32768$2$c2FsdA$a2V5",
		"argon2id$1$0$2$c2FsdA$a2V5",
		"argon2id$1$32768$0$c2FsdA$a2V5",
		"argon2id$1$32768$2$c2FsdA$",
	} {
		if verifyPassword("password123", bad) {
			t.Fatalf("verifyPassword(%q) = true, want false", bad)
		}
	}

	// 4. Failed sign-in map stays strictly bounded under email flooding.
	for i := 0; i < maxFailedEmails+50; i++ {
		svc.signInFailed("u"+strconv.Itoa(i)+"@example.com", now.Add(time.Duration(i)*time.Millisecond))
	}
	svc.mu.Lock()
	n := len(svc.failed)
	svc.mu.Unlock()
	if n > maxFailedEmails {
		t.Fatalf("len(failed) = %d, want <= %d", n, maxFailedEmails)
	}
}
