package conformance_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestSetupOwnerAndConstraints(t *testing.T) {
	harness.Spec(t, "SRV-001")
	rt := harness.Start(t)

	// Invalid setup token -> 401
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/setup", protocol.SetupRequest{
		Token:    "wrong-token",
		Email:    "owner@example.com",
		Password: "correct-horse-battery",
	}, "", &env)
	if resp.StatusCode != http.StatusUnauthorized || env.Error.Code != protocol.ErrUnauthorized {
		t.Fatalf("expected 401 unauthorized for bad token, got %d %+v", resp.StatusCode, env)
	}

	// Short password -> 400
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/setup", protocol.SetupRequest{
		Token:    rt.SetupToken,
		Email:    "owner@example.com",
		Password: "short",
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
		t.Fatalf("expected 400 invalid_request for short password, got %d %+v", resp.StatusCode, env)
	}

	// Valid setup -> 201 + HttpOnly SameSite=Lax cookie
	var authRes protocol.AuthResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/setup", protocol.SetupRequest{
		Token:    rt.SetupToken,
		Email:    "Owner@Example.com",
		Password: "correct-horse-battery",
	}, "", &authRes)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d", resp.StatusCode)
	}
	if authRes.Owner.Email != "owner@example.com" || authRes.Session.ID == "" {
		t.Fatalf("unexpected auth response: %+v", authRes)
	}

	var foundCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "acentric_session" {
			foundCookie = c
		}
	}
	if foundCookie == nil || !foundCookie.HttpOnly || foundCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected HttpOnly SameSite=Lax acentric_session cookie, got %+v", foundCookie)
	}

	// Second setup attempt -> 409 conflict
	resp = rt.DoJSON(t, rt.NewClient(t), http.MethodPost, "/v1/setup", protocol.SetupRequest{
		Token:    rt.SetupToken,
		Email:    "second@example.com",
		Password: "another-long-password",
	}, "", &env)
	if resp.StatusCode != http.StatusConflict || env.Error.Code != protocol.ErrConflict {
		t.Fatalf("expected 409 conflict on second setup, got %d %+v", resp.StatusCode, env)
	}
}

func TestSignInSignOutAndMe(t *testing.T) {
	harness.Spec(t, "SRV-002")
	harness.Spec(t, "SRV-003")
	harness.Spec(t, "SRV-004")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Unauthenticated GET /v1/me -> 401
	anon := rt.NewClient(t)
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/me", nil, "", &env)
	if resp.StatusCode != http.StatusUnauthorized || env.Error.Code != protocol.ErrUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /v1/me, got %d %+v", resp.StatusCode, env)
	}

	// Wrong password -> 401
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email:    "owner@example.com",
		Password: "wrong-password",
	}, "", &env)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong password, got %d", resp.StatusCode)
	}

	// Valid sign-in -> 200
	var signInRes protocol.AuthResponse
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email:    "owner@example.com",
		Password: "strong-password-1",
	}, "", &signInRes)
	if resp.StatusCode != http.StatusOK || signInRes.Session.ID == "" {
		t.Fatalf("expected 200 on sign-in, got %d %+v", resp.StatusCode, signInRes)
	}

	// GET /v1/me returns owner principal
	var principal protocol.Principal
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/me", nil, "", &principal)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /v1/me, got %d", resp.StatusCode)
	}
	if principal.Kind != protocol.PrincipalOwner || principal.Email != "owner@example.com" || principal.Session != signInRes.Session.ID {
		t.Fatalf("unexpected principal: %+v", principal)
	}

	// Sign out -> 204 and subsequent /v1/me -> 401
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/sign-out", nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on sign-out, got %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/me", nil, "", &env)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after sign-out, got %d", resp.StatusCode)
	}
}

func TestPasswordChangeRevokesOtherSessionsAndSessionManagement(t *testing.T) {
	harness.Spec(t, "SRV-005")
	harness.Spec(t, "SRV-006")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "initial-password-1")

	// Open two additional browser sessions
	browserB := rt.NewClient(t)
	var sessB protocol.AuthResponse
	resp := rt.DoJSON(t, browserB, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "initial-password-1",
	}, "", &sessB)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("browserB sign-in failed: %d", resp.StatusCode)
	}

	browserC := rt.NewClient(t)
	var sessC protocol.AuthResponse
	resp = rt.DoJSON(t, browserC, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "initial-password-1",
	}, "", &sessC)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("browserC sign-in failed: %d", resp.StatusCode)
	}

	// GET /v1/sessions lists all 3 active sessions
	var listRes protocol.SessionListResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/sessions", nil, "", &listRes)
	if resp.StatusCode != http.StatusOK || len(listRes.Items) != 3 {
		t.Fatalf("expected 3 sessions, got %d (%d items)", resp.StatusCode, len(listRes.Items))
	}

	// DELETE /v1/sessions/{session} revokes browserC specifically
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sessions/"+sessC.Session.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting session C, got %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, browserC, http.MethodGet, "/v1/me", nil, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected browserC revoked (401), got %d", resp.StatusCode)
	}
	// Deleting missing session -> 404
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sessions/ses_missing", nil, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 deleting missing session, got %d", resp.StatusCode)
	}

	// Change password from rt.Client -> revokes browserB, keeps rt.Client valid
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/me/password", protocol.ChangePasswordRequest{
		CurrentPassword: "wrong-password",
		NewPassword:     "updated-password-2",
	}, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong current password, got %d", resp.StatusCode)
	}

	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/me/password", protocol.ChangePasswordRequest{
		CurrentPassword: "initial-password-1",
		NewPassword:     "updated-password-2",
	}, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 changing password, got %d", resp.StatusCode)
	}

	if resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/me", nil, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected caller session to remain valid, got %d", resp.StatusCode)
	}
	if resp := rt.DoJSON(t, browserB, http.MethodGet, "/v1/me", nil, "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected other session browserB to be revoked, got %d", resp.StatusCode)
	}

	// Old password fails sign-in, new password succeeds
	if resp := rt.DoJSON(t, rt.NewClient(t), http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "initial-password-1",
	}, "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected old password to fail sign-in, got %d", resp.StatusCode)
	}
	if resp := rt.DoJSON(t, rt.NewClient(t), http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "updated-password-2",
	}, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected new password to sign in, got %d", resp.StatusCode)
	}
}

func TestScopedAPIKeysLifecycleAndEnforcement(t *testing.T) {
	harness.Spec(t, "SRV-007")
	harness.Spec(t, "SRV-008")
	harness.Spec(t, "SRV-009")
	harness.Spec(t, "SRV-010")
	harness.Spec(t, "SRV-011")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Reject invalid permission for actor scope (keys:manage is engine-only)
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name:        "bad-actor-key",
		Scope:       protocol.KeyScope{Kind: protocol.ScopeActor, Actor: "act_1"},
		Permissions: []protocol.Permission{protocol.PermKeysManage},
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
		t.Fatalf("expected 400 invalid_request for invalid scope permission, got %d %+v", resp.StatusCode, env)
	}

	// Create engine key (defaults to full engine permissions)
	var engineKey protocol.CreateKeyResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name:  "ci-engine",
		Scope: protocol.KeyScope{Kind: protocol.ScopeEngine},
	}, "", &engineKey)
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(engineKey.Token, "ac_") || engineKey.Key.Prefix == "" {
		t.Fatalf("unexpected engine key creation: %d %+v", resp.StatusCode, engineKey)
	}

	// Advance clock slightly so list ordering is strictly deterministic
	rt.Advance(time.Second)

	// Create engine key WITHOUT keys:manage
	var readOnlyEngine protocol.CreateKeyResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name:        "readonly-engine",
		Scope:       protocol.KeyScope{Kind: protocol.ScopeEngine},
		Permissions: []protocol.Permission{protocol.PermActorsRead, protocol.PermUsageRead},
	}, "", &readOnlyEngine)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for readonly engine key, got %d", resp.StatusCode)
	}

	rt.Advance(time.Second)

	// Create agent key with short expiration (1 hour)
	exp := rt.Now().Add(time.Hour).UnixMilli()
	var agentKey protocol.CreateKeyResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name:      "support-agent-ci",
		Scope:     protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "support"},
		ExpiresAt: &exp,
	}, "", &agentKey)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for agent key, got %d", resp.StatusCode)
	}

	// Bearer auth with agentKey works on GET /v1/me and records lastUsedAt
	anon := rt.NewClient(t)
	var me protocol.Principal
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/me", nil, agentKey.Token, &me)
	if resp.StatusCode != http.StatusOK || me.Kind != protocol.PrincipalKey || me.Scope == nil || me.Scope.Kind != protocol.ScopeAgent || me.Scope.Agent != "support" {
		t.Fatalf("unexpected agent key principal: %d %+v", resp.StatusCode, me)
	}

	// GET /v1/keys/{id} shows prefix + lastUsedAt and never full token
	var fetched protocol.APIKey
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/keys/"+agentKey.Key.ID, nil, engineKey.Token, &fetched)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected engine key with keys:manage to read key, got %d", resp.StatusCode)
	}
	if fetched.LastUsedAt == nil || fetched.Prefix != agentKey.Key.Prefix || fetched.Prefix == agentKey.Token {
		t.Fatalf("unexpected fetched key metadata: %+v", fetched)
	}

	// Paginated GET /v1/keys (limit=2 -> 2 items + cursor -> 1 item)
	var page1 protocol.KeyListResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/keys?limit=2", nil, "", &page1)
	if resp.StatusCode != http.StatusOK || len(page1.Items) != 2 || page1.NextCursor == nil {
		t.Fatalf("expected 2 items + nextCursor on page 1, got %d %+v", resp.StatusCode, page1)
	}
	var page2 protocol.KeyListResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/keys?limit=2&cursor="+*page1.NextCursor, nil, "", &page2)
	if resp.StatusCode != http.StatusOK || len(page2.Items) != 1 || page2.NextCursor != nil {
		t.Fatalf("expected 1 item + nil cursor on page 2, got %d %+v", resp.StatusCode, page2)
	}

	// Scope & permission enforcement: agentKey and readOnlyEngine get 403 on /v1/keys
	for name, tok := range map[string]string{
		"agentKey":       agentKey.Token,
		"readOnlyEngine": readOnlyEngine.Token,
	} {
		resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/keys", nil, tok, &env)
		if resp.StatusCode != http.StatusForbidden || env.Error.Code != protocol.ErrForbidden {
			t.Fatalf("%s expected 403 forbidden on /v1/keys, got %d %+v", name, resp.StatusCode, env)
		}
	}

	// API keys cannot call owner-session endpoints (/v1/sessions, /v1/me/password)
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/sessions", nil, engineKey.Token, &env)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for API key on /v1/sessions, got %d", resp.StatusCode)
	}

	// Expiration enforcement via deterministic clock advance -> 401
	rt.Advance(2 * time.Hour)
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/me", nil, agentKey.Token, &env)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired API key, got %d", resp.StatusCode)
	}

	// Immediate revocation via DELETE /v1/keys/{id}
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/keys/"+engineKey.Key.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting key, got %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/me", nil, engineKey.Token, &env)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after key revocation, got %d", resp.StatusCode)
	}
}

func TestAuthenticatedSecretSealing(t *testing.T) {
	harness.Spec(t, "SRV-012")

	keyA := bytes.Repeat([]byte{0x42}, 32)
	keyB := bytes.Repeat([]byte{0x99}, 32)

	sealerA, err := harness.NewSealer(keyA)
	if err != nil {
		t.Fatalf("NewSealer(keyA): %v", err)
	}
	sealerB, err := harness.NewSealer(keyB)
	if err != nil {
		t.Fatalf("NewSealer(keyB): %v", err)
	}

	plaintext := []byte("sk-live-very-secret-stripe-key")
	ct1, err := sealerA.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal #1: %v", err)
	}
	ct2, err := sealerA.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal #2: %v", err)
	}

	if bytes.Equal(ct1, ct2) {
		t.Fatalf("expected distinct ciphertexts due to random nonces")
	}
	if bytes.Contains(ct1, plaintext) {
		t.Fatalf("ciphertext contains raw plaintext")
	}

	opened, err := sealerA.Open(ct1)
	if err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("Open round-trip failed: err=%v got=%q", err, string(opened))
	}

	// Tampered ciphertext rejected
	tampered := append([]byte(nil), ct1...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := sealerA.Open(tampered); err == nil {
		t.Fatalf("expected Open to reject tampered ciphertext")
	}

	// Wrong key rejected
	if _, err := sealerB.Open(ct1); err == nil {
		t.Fatalf("expected Open to reject wrong key")
	}
}
