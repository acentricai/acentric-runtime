package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/mail"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	minPasswordLen = 8
	sessionTTL     = 30 * 24 * time.Hour

	argonTime    uint32 = 1
	argonMemory  uint32 = 32 * 1024 // 32 MiB — strong & fast in tests and production
	argonThreads uint8  = 2
	argonKeyLen  uint32 = 32
)

// AuthService manages single-owner setup, sessions, and scoped API keys.
type AuthService struct {
	store Store
	audit AuditRecorder
	now   func() time.Time

	mu             sync.Mutex
	setupTokenHash string
	// adminKeyHash is the hash of the key the server was started with: "" for none ([SRV-037]).
	adminKeyHash string
	// failed is each email's failed sign-ins, while they count ([SRV-038]).
	failed map[string]failedSignIns
}

// Signing in as an email that failed too many times is refused for a while, whatever is given
// ([SRV-038]): after the fifth failure 30 s, doubling with each one after, at most 15 min.
// Failures a day apart are no try at a password: the count starts again.
const (
	signInAttempts   = 5
	signInFirstWait  = 30 * time.Second
	signInLongest    = 15 * time.Minute
	signInForgetting = 24 * time.Hour
)

type failedSignIns struct {
	count int
	until time.Time
	at    time.Time
}

// TooManyAttempts is a sign-in refused as its email failed too many times.
type TooManyAttempts struct{ Wait time.Duration }

func (e *TooManyAttempts) Error() string {
	return fmt.Sprintf("Signing in failed too many times: try again in %d seconds", int64(math.Ceil(e.Wait.Seconds())))
}

func (e *TooManyAttempts) Is(target error) bool { return target == ErrRateLimited }

// RetryAfter is how long until signing in is taken again.
func (e *TooManyAttempts) RetryAfter() time.Duration { return e.Wait }

// throttled is the refusal for signing in as email now, or nil.
func (a *AuthService) throttled(email string, now time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A wait is never longer than a day: failures as old as that are refused for nothing.
	if failed, ok := a.failed[email]; ok && failed.until.After(now) {
		return &TooManyAttempts{Wait: failed.until.Sub(now)}
	}
	return nil
}

// signInFailed counts a failed sign-in as email, and forgets those of a day ago.
func (a *AuthService) signInFailed(email string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failed == nil {
		a.failed = map[string]failedSignIns{}
	}
	failed := a.failed[email]
	if now.Sub(failed.at) > signInForgetting {
		failed = failedSignIns{}
	}
	count := failed.count + 1
	var wait time.Duration
	if count >= signInAttempts {
		wait = signInLongest
		if shift := count - signInAttempts; shift < 16 {
			wait = min(signInFirstWait<<shift, signInLongest)
		}
	}
	a.failed[email] = failedSignIns{count: count, until: now.Add(wait), at: now}
	for other, f := range a.failed {
		if now.Sub(f.at) > signInForgetting {
			delete(a.failed, other)
		}
	}
}

// AdminKeyID is the ID of the key a server is started with, ACENTRIC_ADMIN_KEY ([SRV-037]).
const AdminKeyID = "key_00000000000000000000000000"

// SetAdminKey is the key the server was started with, which may do everything.
func (a *AuthService) SetAdminKey(token string) {
	if token == "" {
		a.adminKeyHash = ""
		return
	}
	a.adminKeyHash = hashToken(token)
}

// FirstKey makes the first key of a server that nothing can call yet: one started with no
// admin key, which has none. It is the key, to be shown once, or "" when there is a way in.
func (a *AuthService) FirstKey(ctx context.Context) (string, error) {
	if a.adminKeyHash != "" {
		return "", nil
	}
	keys, _, err := a.store.ListAPIKeys(ctx, 1, "")
	if err != nil {
		return "", err
	}
	if len(keys) > 0 {
		return "", nil
	}
	made, err := a.CreateAPIKey(ctx, protocol.Principal{Kind: protocol.PrincipalOwner}, protocol.CreateKeyRequest{
		Name:  "The first key, made when the server first started",
		Scope: protocol.KeyScope{Kind: protocol.ScopeEngine},
	})
	if err != nil {
		return "", err
	}
	return made.Token, nil
}

// SetAudit attaches an immutable audit recorder for key mutations.
func (a *AuthService) SetAudit(audit AuditRecorder) { a.audit = audit }

// NewAuthService creates an AuthService. If setupToken is empty, a cryptographically random
// one-time setup token is generated and returned alongside the service.
func NewAuthService(store Store, setupToken string, now func() time.Time) (*AuthService, string, error) {
	if now == nil {
		now = time.Now
	}
	if setupToken == "" {
		raw, err := randomHex(24)
		if err != nil {
			return nil, "", fmt.Errorf("generate setup token: %w", err)
		}
		setupToken = "setup_" + raw
	}
	return &AuthService{
		store:          store,
		now:            now,
		setupTokenHash: hashToken(setupToken),
	}, setupToken, nil
}

// Setup creates the single owner account using the one-time setup token and starts a session.
func (a *AuthService) Setup(ctx context.Context, req protocol.SetupRequest) (protocol.AuthResponse, string, error) {
	existing, err := a.store.GetOwner(ctx)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return protocol.AuthResponse{}, "", err
	}
	if existing != nil {
		return protocol.AuthResponse{}, "", fmt.Errorf("%w: owner account already exists", ErrConflict)
	}

	a.mu.Lock()
	expectedHash := a.setupTokenHash
	a.mu.Unlock()

	if expectedHash == "" || req.Token == "" || !constantTimeEqual(hashToken(req.Token), expectedHash) {
		return protocol.AuthResponse{}, "", fmt.Errorf("%w: invalid setup token", ErrUnauthorized)
	}

	email, err := normalizeEmail(req.Email)
	if err != nil {
		return protocol.AuthResponse{}, "", fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	if len(req.Password) < minPasswordLen {
		return protocol.AuthResponse{}, "", fmt.Errorf("%w: password must be at least %d characters", ErrInvalidRequest, minPasswordLen)
	}

	pwHash, err := hashPassword(req.Password)
	if err != nil {
		return protocol.AuthResponse{}, "", err
	}

	nowMs := a.now().UnixMilli()
	ownerRec := OwnerRecord{
		Email:        email,
		PasswordHash: pwHash,
		CreatedAt:    nowMs,
	}
	if err := a.store.CreateOwner(ctx, ownerRec); err != nil {
		return protocol.AuthResponse{}, "", err
	}

	// Invalidate setup token permanently once owner is created.
	a.mu.Lock()
	a.setupTokenHash = ""
	a.mu.Unlock()

	sess, rawToken, err := a.newSession(ctx)
	if err != nil {
		return protocol.AuthResponse{}, "", err
	}
	return protocol.AuthResponse{
		Owner:   protocol.Owner{Email: ownerRec.Email, CreatedAt: ownerRec.CreatedAt},
		Session: sess,
	}, rawToken, nil
}

// SignIn authenticates the single owner with email + password and creates a new session.
func (a *AuthService) SignIn(ctx context.Context, req protocol.SignInRequest) (protocol.AuthResponse, string, error) {
	email, err := normalizeEmail(req.Email)
	if err != nil {
		return protocol.AuthResponse{}, "", fmt.Errorf("%w: invalid credentials", ErrUnauthorized)
	}
	now := a.now()
	if err := a.throttled(email, now); err != nil {
		return protocol.AuthResponse{}, "", err
	}
	owner, err := a.store.GetOwner(ctx)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			a.signInFailed(email, now)
			return protocol.AuthResponse{}, "", fmt.Errorf("%w: invalid credentials", ErrUnauthorized)
		}
		return protocol.AuthResponse{}, "", err
	}
	if owner.Email != email || !verifyPassword(req.Password, owner.PasswordHash) {
		a.signInFailed(email, now)
		return protocol.AuthResponse{}, "", fmt.Errorf("%w: invalid credentials", ErrUnauthorized)
	}
	a.mu.Lock()
	delete(a.failed, email)
	a.mu.Unlock()

	sess, rawToken, err := a.newSession(ctx)
	if err != nil {
		return protocol.AuthResponse{}, "", err
	}
	return protocol.AuthResponse{
		Owner:   protocol.Owner{Email: owner.Email, CreatedAt: owner.CreatedAt},
		Session: sess,
	}, rawToken, nil
}

// AuthenticateSession validates a raw session cookie token and returns the owner Principal.
func (a *AuthService) AuthenticateSession(ctx context.Context, rawToken string) (protocol.Principal, error) {
	if rawToken == "" {
		return protocol.Principal{}, ErrUnauthorized
	}
	sess, err := a.store.GetSessionByTokenHash(ctx, hashToken(rawToken))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return protocol.Principal{}, ErrUnauthorized
		}
		return protocol.Principal{}, err
	}
	nowMs := a.now().UnixMilli()
	if sess.ExpiresAt <= nowMs {
		_ = a.store.DeleteSession(ctx, sess.ID)
		return protocol.Principal{}, ErrUnauthorized
	}
	owner, err := a.store.GetOwner(ctx)
	if err != nil {
		return protocol.Principal{}, ErrUnauthorized
	}
	_ = a.store.TouchSession(ctx, sess.ID, nowMs)
	return protocol.Principal{
		Kind:    protocol.PrincipalOwner,
		Email:   owner.Email,
		Session: sess.ID,
	}, nil
}

// AuthenticateBearer validates a raw API key token and returns the key Principal.
func (a *AuthService) AuthenticateBearer(ctx context.Context, rawToken string) (protocol.Principal, error) {
	if rawToken == "" {
		return protocol.Principal{}, ErrUnauthorized
	}
	if a.adminKeyHash != "" && constantTimeEqual(hashToken(rawToken), a.adminKeyHash) {
		scope := protocol.KeyScope{Kind: protocol.ScopeEngine}
		perms, _ := protocol.ResolvePermissions(protocol.ScopeEngine, nil)
		return protocol.Principal{Kind: protocol.PrincipalKey, ID: AdminKeyID, Name: "admin", Scope: &scope, Permissions: perms}, nil
	}
	rec, err := a.store.GetAPIKeyByTokenHash(ctx, hashToken(rawToken))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return protocol.Principal{}, ErrUnauthorized
		}
		return protocol.Principal{}, err
	}
	nowMs := a.now().UnixMilli()
	if rec.ExpiresAt != nil && *rec.ExpiresAt <= nowMs {
		return protocol.Principal{}, ErrUnauthorized
	}
	_ = a.store.TouchAPIKey(ctx, rec.ID, nowMs)
	scope := rec.Scope
	return protocol.Principal{
		Kind:        protocol.PrincipalKey,
		ID:          rec.ID,
		Name:        rec.Name,
		Scope:       &scope,
		Permissions: rec.Permissions,
	}, nil
}

// SignOut revokes the caller's active owner session.
func (a *AuthService) SignOut(ctx context.Context, p protocol.Principal) error {
	if !p.IsOwner() || p.Session == "" {
		return fmt.Errorf("%w: owner session required", ErrForbidden)
	}
	return a.store.DeleteSession(ctx, p.Session)
}

// ChangePassword updates the owner's password and revokes all other sessions.
func (a *AuthService) ChangePassword(ctx context.Context, p protocol.Principal, req protocol.ChangePasswordRequest) error {
	if !p.IsOwner() {
		return fmt.Errorf("%w: owner session required", ErrForbidden)
	}
	if len(req.NewPassword) < minPasswordLen {
		return fmt.Errorf("%w: new password must be at least %d characters", ErrInvalidRequest, minPasswordLen)
	}
	owner, err := a.store.GetOwner(ctx)
	if err != nil {
		return err
	}
	if !verifyPassword(req.CurrentPassword, owner.PasswordHash) {
		return fmt.Errorf("%w: current password is incorrect", ErrUnauthorized)
	}
	newHash, err := hashPassword(req.NewPassword)
	if err != nil {
		return err
	}
	if err := a.store.UpdateOwnerPassword(ctx, newHash); err != nil {
		return err
	}
	return a.store.DeleteOtherSessions(ctx, p.Session)
}

// ListSessions lists all non-expired owner sessions.
func (a *AuthService) ListSessions(ctx context.Context, p protocol.Principal) ([]protocol.Session, error) {
	if !p.IsOwner() {
		return nil, fmt.Errorf("%w: owner session required", ErrForbidden)
	}
	recs, err := a.store.ListSessions(ctx, a.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	out := make([]protocol.Session, 0, len(recs))
	for _, r := range recs {
		out = append(out, protocol.Session{
			ID:         r.ID,
			CreatedAt:  r.CreatedAt,
			ExpiresAt:  r.ExpiresAt,
			LastUsedAt: r.LastUsedAt,
			Current:    r.ID == p.Session,
		})
	}
	return out, nil
}

// DeleteSession revokes a specific owner session.
func (a *AuthService) DeleteSession(ctx context.Context, p protocol.Principal, sessionID string) error {
	if !p.IsOwner() {
		return fmt.Errorf("%w: owner session required", ErrForbidden)
	}
	return a.store.DeleteSession(ctx, sessionID)
}

// CreateAPIKey issues a scoped API key and returns the full secret token exactly once.
func (a *AuthService) CreateAPIKey(ctx context.Context, p protocol.Principal, req protocol.CreateKeyRequest) (protocol.CreateKeyResponse, error) {
	if !p.CanEngine(protocol.PermKeysManage) {
		return protocol.CreateKeyResponse{}, fmt.Errorf("%w: requires engine keys:manage permission", ErrForbidden)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.CreateKeyResponse{}, fmt.Errorf("%w: key name is required", ErrInvalidRequest)
	}
	if err := req.Scope.Validate(); err != nil {
		return protocol.CreateKeyResponse{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	perms, err := protocol.ResolvePermissions(req.Scope.Kind, req.Permissions)
	if err != nil {
		return protocol.CreateKeyResponse{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	nowMs := a.now().UnixMilli()
	if req.ExpiresAt != nil && *req.ExpiresAt <= nowMs {
		return protocol.CreateKeyResponse{}, fmt.Errorf("%w: expiresAt must be in the future", ErrInvalidRequest)
	}

	idHex, err := randomHex(13) // 26 hex chars
	if err != nil {
		return protocol.CreateKeyResponse{}, err
	}
	tokenBody, err := randomHex(24) // 48 hex chars (192 bits entropy)
	if err != nil {
		return protocol.CreateKeyResponse{}, err
	}
	rawToken := "ac_" + tokenBody
	prefix := rawToken[:11] // "ac_" + 8 hex chars

	rec := APIKeyRecord{
		ID:          "key_" + idHex,
		Name:        name,
		Prefix:      prefix,
		TokenHash:   hashToken(rawToken),
		Scope:       req.Scope,
		Permissions: perms,
		ExpiresAt:   req.ExpiresAt,
		CreatedAt:   nowMs,
	}
	if err := a.store.CreateAPIKey(ctx, rec); err != nil {
		return protocol.CreateKeyResponse{}, err
	}
	if a.audit != nil {
		a.audit.RecordAudit(ctx, p, "key.create", "key", rec.ID, rec.Name, map[string]any{"scope": rec.Scope.Kind, "prefix": rec.Prefix})
	}
	return protocol.CreateKeyResponse{
		Key:   recordToAPIKey(rec),
		Token: rawToken,
	}, nil
}

// ListAPIKeys returns paginated API key metadata (never tokens or hashes).
func (a *AuthService) ListAPIKeys(ctx context.Context, p protocol.Principal, limit int, cursor string) (protocol.KeyListResponse, error) {
	if !p.CanEngine(protocol.PermKeysManage) {
		return protocol.KeyListResponse{}, fmt.Errorf("%w: requires engine keys:manage permission", ErrForbidden)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	recs, next, err := a.store.ListAPIKeys(ctx, limit, cursor)
	if err != nil {
		return protocol.KeyListResponse{}, err
	}
	items := make([]protocol.APIKey, 0, len(recs))
	for _, r := range recs {
		items = append(items, recordToAPIKey(r))
	}
	return protocol.KeyListResponse{Items: items, NextCursor: next}, nil
}

// GetAPIKey returns metadata for one API key.
func (a *AuthService) GetAPIKey(ctx context.Context, p protocol.Principal, id string) (protocol.APIKey, error) {
	if !p.CanEngine(protocol.PermKeysManage) {
		return protocol.APIKey{}, fmt.Errorf("%w: requires engine keys:manage permission", ErrForbidden)
	}
	rec, err := a.store.GetAPIKey(ctx, id)
	if err != nil {
		return protocol.APIKey{}, err
	}
	return recordToAPIKey(*rec), nil
}

// DeleteAPIKey revokes an API key immediately.
func (a *AuthService) DeleteAPIKey(ctx context.Context, p protocol.Principal, id string) error {
	if !p.CanEngine(protocol.PermKeysManage) {
		return fmt.Errorf("%w: requires engine keys:manage permission", ErrForbidden)
	}
	if err := a.store.DeleteAPIKey(ctx, id); err != nil {
		return err
	}
	if a.audit != nil {
		a.audit.RecordAudit(ctx, p, "key.delete", "key", id, "", nil)
	}
	return nil
}

func (a *AuthService) newSession(ctx context.Context) (protocol.Session, string, error) {
	idHex, err := randomHex(13)
	if err != nil {
		return protocol.Session{}, "", err
	}
	rawToken, err := randomHex(32)
	if err != nil {
		return protocol.Session{}, "", err
	}
	now := a.now()
	rec := SessionRecord{
		ID:        "ses_" + idHex,
		TokenHash: hashToken(rawToken),
		CreatedAt: now.UnixMilli(),
		ExpiresAt: now.Add(sessionTTL).UnixMilli(),
	}
	if err := a.store.CreateSession(ctx, rec); err != nil {
		return protocol.Session{}, "", err
	}
	return protocol.Session{
		ID:        rec.ID,
		CreatedAt: rec.CreatedAt,
		ExpiresAt: rec.ExpiresAt,
		Current:   true,
	}, rawToken, nil
}

func recordToAPIKey(r APIKeyRecord) protocol.APIKey {
	return protocol.APIKey{
		ID:          r.ID,
		Name:        r.Name,
		Prefix:      r.Prefix,
		Scope:       r.Scope,
		Permissions: r.Permissions,
		ExpiresAt:   r.ExpiresAt,
		LastUsedAt:  r.LastUsedAt,
		CreatedAt:   r.CreatedAt,
	}
}

func normalizeEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	addr, err := mail.ParseAddress(trimmed)
	if err != nil || addr.Address != trimmed || !strings.Contains(trimmed, "@") {
		return "", errors.New("valid email is required")
	}
	return trimmed, nil
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	derived := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("argon2id$%d$%d$%d$%s$%s",
		argonTime, argonMemory, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(derived),
	), nil
}

func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "argon2id" {
		return false
	}
	var t, m uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[1]+" "+parts[2]+" "+parts[3], "%d %d %d", &t, &m, &p); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	actual := argon2.IDKey([]byte(password), salt, t, m, p, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
