package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type pendingSignIn struct {
	id          string
	providerID  string
	name        string
	makeDefault bool
	accountID   *string
	flow        protocol.SignInFlow
	url         string
	userCode    *string
	expiresAt   int64
	state       string
	inFlight    bool
}

// SealedAPIKeyPayload is the JSON envelope sealed at rest for api_key provider accounts.
type SealedAPIKeyPayload struct {
	APIKey string `json:"apiKey"`
}

// AccountService manages LLM provider accounts and unified interactive sign-ins.
type AccountService struct {
	store      Store
	sealer     kit.Sealer
	registry   *Registry
	refCounter AccountRefCounter
	audit      kit.AuditRecorder
	now        func() time.Time

	signInMu sync.Mutex
	signIns  map[string]*pendingSignIn
}

// SetAudit attaches an immutable audit recorder for account mutations.
func (s *AccountService) SetAudit(audit kit.AuditRecorder) { s.audit = audit }

// NewAccountService constructs an AccountService.
func NewAccountService(store Store, sealer kit.Sealer, registry *Registry, refCounter AccountRefCounter, now func() time.Time) *AccountService {
	if now == nil {
		now = time.Now
	}
	if refCounter == nil {
		if rc, ok := store.(AccountRefCounter); ok {
			refCounter = rc
		}
	}
	return &AccountService{
		store:      store,
		sealer:     sealer,
		registry:   registry,
		refCounter: refCounter,
		now:        now,
		signIns:    make(map[string]*pendingSignIn),
	}
}

// ListProviders returns all enabled providers.
func (s *AccountService) ListProviders() []protocol.Provider {
	return s.registry.ListSpecs()
}

// GetProvider returns one enabled provider by ID.
func (s *AccountService) GetProvider(id string) (protocol.Provider, error) {
	p, ok := s.registry.Get(id)
	if !ok {
		return protocol.Provider{}, fmt.Errorf("%w: provider %q not found", kit.ErrNotFound, id)
	}
	return p.Describe(), nil
}

// CreateAccount verifies and creates a new api_key account.
func (s *AccountService) CreateAccount(ctx context.Context, principal protocol.Principal, req protocol.CreateAccountRequest) (protocol.Account, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	prov, ok := s.registry.Get(req.Provider)
	if !ok {
		return protocol.Account{}, fmt.Errorf("%w: provider %q not found", kit.ErrNotFound, req.Provider)
	}
	spec := prov.Describe()
	if spec.Auth.Type != protocol.ProviderAuthAPIKey {
		return protocol.Account{}, fmt.Errorf("%w: provider %q uses sign_in; use POST /v1/sign-ins", kit.ErrInvalidRequest, req.Provider)
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.Account{}, fmt.Errorf("%w: account name is required", kit.ErrInvalidRequest)
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		return protocol.Account{}, fmt.Errorf("%w: apiKey is required", kit.ErrInvalidRequest)
	}

	baseURL, err := validateBaseURL(req.BaseURL, spec.Auth.CustomBaseURL)
	if err != nil {
		return protocol.Account{}, err
	}

	rawURL := ""
	if baseURL != nil {
		rawURL = *baseURL
	}
	if err := prov.VerifyAPIKey(ctx, protocol.NewSecret(apiKey), rawURL); err != nil {
		return protocol.Account{}, mapProviderError(err)
	}

	sealed, err := s.sealAPIKey(apiKey)
	if err != nil {
		return protocol.Account{}, err
	}

	idHex, err := kit.RandomHex(13)
	if err != nil {
		return protocol.Account{}, err
	}

	rec, err := s.store.CreateAccount(ctx, AccountRecord{
		ID:               "acc_" + idHex,
		Provider:         req.Provider,
		Name:             name,
		Credential:       protocol.CredentialAPIKey,
		SealedCredential: sealed,
		BaseURL:          baseURL,
		Default:          req.Default,
		CreatedAt:        s.now().UnixMilli(),
	})
	if err != nil {
		return protocol.Account{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, principal, "account.create", "account", rec.ID, rec.Name, map[string]any{"provider": rec.Provider})
	}
	return s.toAccountDTO(ctx, rec)
}

// GetAccount reads one account (never credentials).
func (s *AccountService) GetAccount(ctx context.Context, principal protocol.Principal, id string) (protocol.Account, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return protocol.Account{}, err
	}
	return s.toAccountDTO(ctx, *rec)
}

// ListAccounts returns paginated accounts optionally filtered by provider.
func (s *AccountService) ListAccounts(ctx context.Context, principal protocol.Principal, provider string, limit int, cursor string) (protocol.AccountListResponse, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.AccountListResponse{}, fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	limit = kit.ClampLimit(limit)
	recs, next, err := s.store.ListAccounts(ctx, provider, limit, cursor)
	if err != nil {
		return protocol.AccountListResponse{}, err
	}
	items := make([]protocol.Account, 0, len(recs))
	for _, r := range recs {
		dto, err := s.toAccountDTO(ctx, r)
		if err != nil {
			return protocol.AccountListResponse{}, err
		}
		items = append(items, dto)
	}
	return protocol.AccountListResponse{Items: items, NextCursor: next}, nil
}

// UpdateAccount updates name, apiKey, baseUrl, or default on an existing account.
func (s *AccountService) UpdateAccount(ctx context.Context, principal protocol.Principal, id string, req protocol.UpdateAccountRequest) (protocol.Account, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	existing, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return protocol.Account{}, err
	}
	prov, ok := s.registry.Get(existing.Provider)
	if !ok {
		return protocol.Account{}, fmt.Errorf("%w: provider %q not available", kit.ErrUnavailable, existing.Provider)
	}
	spec := prov.Describe()

	updated := *existing
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			return protocol.Account{}, fmt.Errorf("%w: account name cannot be empty", kit.ErrInvalidRequest)
		}
		updated.Name = trimmed
	}

	needVerify := false
	var apiKeyToVerify string

	if req.APIKey != nil {
		if existing.Credential != protocol.CredentialAPIKey {
			return protocol.Account{}, fmt.Errorf("%w: cannot set apiKey on a sign-in account", kit.ErrInvalidRequest)
		}
		trimmedKey := strings.TrimSpace(*req.APIKey)
		if trimmedKey == "" {
			return protocol.Account{}, fmt.Errorf("%w: apiKey cannot be empty", kit.ErrInvalidRequest)
		}
		apiKeyToVerify = trimmedKey
		needVerify = true
	}

	if req.BaseURL.Set {
		if existing.Credential != protocol.CredentialAPIKey {
			return protocol.Account{}, fmt.Errorf("%w: cannot set baseUrl on a sign-in account", kit.ErrInvalidRequest)
		}
		validated, err := validateBaseURL(req.BaseURL.Value, spec.Auth.CustomBaseURL)
		if err != nil {
			return protocol.Account{}, err
		}
		updated.BaseURL = validated
		needVerify = true
	}

	if req.Default != nil {
		if !*req.Default {
			return protocol.Account{}, fmt.Errorf("%w: default can only be set to true", kit.ErrInvalidRequest)
		}
		updated.Default = true
	}

	if needVerify {
		if apiKeyToVerify == "" {
			opened, err := s.openAPIKey(existing.SealedCredential)
			if err != nil {
				return protocol.Account{}, err
			}
			apiKeyToVerify = opened
		}
		rawURL := ""
		if updated.BaseURL != nil {
			rawURL = *updated.BaseURL
		}
		if err := prov.VerifyAPIKey(ctx, protocol.NewSecret(apiKeyToVerify), rawURL); err != nil {
			return protocol.Account{}, mapProviderError(err)
		}
		if req.APIKey != nil {
			sealed, err := s.sealAPIKey(apiKeyToVerify)
			if err != nil {
				return protocol.Account{}, err
			}
			updated.SealedCredential = sealed
		}
	}

	saved, err := s.store.UpdateAccount(ctx, updated)
	if err != nil {
		return protocol.Account{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, principal, "account.update", "account", saved.ID, saved.Name, map[string]any{"provider": saved.Provider})
	}
	return s.toAccountDTO(ctx, saved)
}

// DeleteAccount removes an account unless non-archived actors still reference it.
func (s *AccountService) DeleteAccount(ctx context.Context, principal protocol.Principal, id string) error {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	existing, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	refs, err := s.countAccountActors(ctx, id)
	if err != nil {
		return err
	}
	if refs > 0 {
		return fmt.Errorf("%w: account %q is referenced by %d active actor(s)", kit.ErrConflict, id, refs)
	}
	if err := s.store.DeleteAccount(ctx, id); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, principal, "account.delete", "account", existing.ID, existing.Name, map[string]any{"provider": existing.Provider})
	}
	if existing.Credential != protocol.CredentialAPIKey {
		prov, ok := s.registry.Get(existing.Provider)
		raw, err := s.sealer.Open(existing.SealedCredential)
		if !ok || err != nil || prov.EndAccount(ctx, raw) != nil {
			return fmt.Errorf("%w: account deleted locally, but remote sign-out was not confirmed. Disconnect the app in the provider's settings", kit.ErrProviderFailed)
		}
	}
	return nil
}

// StartSignIn begins a unified interactive sign-in or re-auth flow.
func (s *AccountService) StartSignIn(ctx context.Context, principal protocol.Principal, req protocol.StartSignInRequest) (protocol.SignIn, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.SignIn{}, fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	s.cleanupExpiredSignIns(ctx)

	var (
		providerID   string
		name         string
		accountID    *string
		existingCred []byte
	)
	if req.Account != "" {
		if req.Provider != "" || req.Name != "" {
			return protocol.SignIn{}, fmt.Errorf("%w: re-auth specifies only account", kit.ErrInvalidRequest)
		}
		existing, err := s.store.GetAccount(ctx, req.Account)
		if err != nil {
			return protocol.SignIn{}, err
		}
		providerID = existing.Provider
		name = existing.Name
		aid := existing.ID
		accountID = &aid
		if raw, err := s.sealer.Open(existing.SealedCredential); err == nil {
			existingCred = raw
		}
	} else {
		providerID = req.Provider
		name = strings.TrimSpace(req.Name)
		if providerID == "" || name == "" {
			return protocol.SignIn{}, fmt.Errorf("%w: provider and name are required", kit.ErrInvalidRequest)
		}
	}

	prov, ok := s.registry.Get(providerID)
	if !ok {
		return protocol.SignIn{}, fmt.Errorf("%w: provider %q not found", kit.ErrNotFound, providerID)
	}
	spec := prov.Describe()
	if spec.Auth.Type != protocol.ProviderAuthSignIn {
		return protocol.SignIn{}, fmt.Errorf("%w: provider %q does not use sign_in auth", kit.ErrInvalidRequest, providerID)
	}

	var started PendingSignInData
	var err error
	if accountID != nil && len(existingCred) > 0 {
		if reauth, ok := prov.(SignInReauthProvider); ok {
			started, err = reauth.StartSignInAgain(ctx, existingCred)
		} else {
			started, err = prov.StartSignIn(ctx)
		}
	} else {
		started, err = prov.StartSignIn(ctx)
	}
	if err != nil {
		return protocol.SignIn{}, mapProviderError(err)
	}

	idHex, err := kit.RandomHex(13)
	if err != nil {
		return protocol.SignIn{}, err
	}
	expiresAt := started.ExpiresAt
	if expiresAt == 0 {
		expiresAt = s.now().Add(10 * time.Minute).UnixMilli()
	}

	p := &pendingSignIn{
		id:          "sin_" + idHex,
		providerID:  providerID,
		name:        name,
		makeDefault: req.Default,
		accountID:   accountID,
		flow:        started.Flow,
		url:         started.URL,
		userCode:    started.UserCode,
		expiresAt:   expiresAt,
		state:       started.State,
	}

	s.signInMu.Lock()
	s.signIns[p.id] = p
	s.signInMu.Unlock()

	return pendingToDTO(p), nil
}

// GetSignIn reads an active pending sign-in.
func (s *AccountService) GetSignIn(ctx context.Context, principal protocol.Principal, id string) (protocol.SignIn, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.SignIn{}, fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	s.cleanupExpiredSignIns(ctx)

	s.signInMu.Lock()
	p, ok := s.signIns[id]
	s.signInMu.Unlock()
	if !ok {
		return protocol.SignIn{}, fmt.Errorf("%w: sign-in %q not found", kit.ErrNotFound, id)
	}
	return pendingToDTO(p), nil
}

// CompleteSignIn finishes a pending sign-in and creates or updates the sealed Account.
func (s *AccountService) CompleteSignIn(ctx context.Context, principal protocol.Principal, id string, req protocol.CompleteSignInRequest) (protocol.Account, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	s.cleanupExpiredSignIns(ctx)

	s.signInMu.Lock()
	p, ok := s.signIns[id]
	if !ok {
		s.signInMu.Unlock()
		return protocol.Account{}, fmt.Errorf("%w: sign-in %q not found", kit.ErrNotFound, id)
	}
	if p.inFlight {
		s.signInMu.Unlock()
		return protocol.Account{}, fmt.Errorf("%w: sign-in %q is already being completed", kit.ErrConflict, id)
	}
	p.inFlight = true
	s.signInMu.Unlock()

	keepPending := false
	defer func() {
		s.signInMu.Lock()
		if keepPending {
			p.inFlight = false
		} else {
			delete(s.signIns, id)
		}
		s.signInMu.Unlock()
	}()

	prov, ok := s.registry.Get(p.providerID)
	if !ok {
		return protocol.Account{}, fmt.Errorf("%w: provider %q unavailable", kit.ErrUnavailable, p.providerID)
	}

	cred, err := prov.CompleteSignIn(ctx, p.state, req)
	if err != nil {
		var pErr *ProviderError
		if errors.As(err, &pErr) && pErr.Recoverable {
			keepPending = true
		}
		return protocol.Account{}, mapProviderError(err)
	}

	sealed, err := s.sealer.Seal(cred.Payload)
	if err != nil {
		return protocol.Account{}, err
	}

	var saved AccountRecord
	action := "account.create"
	if p.accountID != nil {
		action = "account.update"
		existing, err := s.store.GetAccount(ctx, *p.accountID)
		if err != nil {
			return protocol.Account{}, err
		}
		updated := *existing
		updated.Credential = cred.Kind
		updated.SealedCredential = sealed
		updated.SignInEmail = cred.Email
		updated.SignInSignedOut = ""
		saved, err = s.store.UpdateAccount(ctx, updated)
		if err != nil {
			return protocol.Account{}, err
		}
	} else {
		idHex, err := kit.RandomHex(13)
		if err != nil {
			return protocol.Account{}, err
		}
		saved, err = s.store.CreateAccount(ctx, AccountRecord{
			ID:               "acc_" + idHex,
			Provider:         p.providerID,
			Name:             p.name,
			Credential:       cred.Kind,
			SealedCredential: sealed,
			SignInEmail:      cred.Email,
			Default:          p.makeDefault,
			CreatedAt:        s.now().UnixMilli(),
		})
		if err != nil {
			return protocol.Account{}, err
		}
	}

	if s.audit != nil {
		s.audit.RecordAudit(ctx, principal, action, "account", saved.ID, saved.Name, map[string]any{"provider": saved.Provider})
	}
	return s.toAccountDTO(ctx, saved)
}

// CancelSignIn cancels a pending sign-in and notifies the provider via AbandonSignIn.
func (s *AccountService) CancelSignIn(ctx context.Context, principal protocol.Principal, id string) error {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return fmt.Errorf("%w: requires accounts:manage permission", kit.ErrForbidden)
	}
	s.cleanupExpiredSignIns(ctx)

	s.signInMu.Lock()
	p, ok := s.signIns[id]
	if ok {
		delete(s.signIns, id)
	}
	s.signInMu.Unlock()
	if !ok {
		return fmt.Errorf("%w: sign-in %q not found", kit.ErrNotFound, id)
	}
	if prov, ok := s.registry.Get(p.providerID); ok {
		_ = prov.AbandonSignIn(ctx, p.state)
	}
	return nil
}

func (s *AccountService) cleanupExpiredSignIns(ctx context.Context) {
	nowMs := s.now().UnixMilli()
	var expired []*pendingSignIn
	s.signInMu.Lock()
	for id, p := range s.signIns {
		if p.expiresAt <= nowMs {
			expired = append(expired, p)
			delete(s.signIns, id)
		}
	}
	s.signInMu.Unlock()
	for _, p := range expired {
		if prov, ok := s.registry.Get(p.providerID); ok {
			_ = prov.AbandonSignIn(ctx, p.state)
		}
	}
}

func (s *AccountService) countAccountActors(ctx context.Context, accountID string) (int, error) {
	if s.refCounter == nil {
		return 0, nil
	}
	return s.refCounter.CountAccountActors(ctx, accountID)
}

func (s *AccountService) sealAPIKey(raw string) ([]byte, error) {
	b, err := json.Marshal(SealedAPIKeyPayload{APIKey: raw})
	if err != nil {
		return nil, err
	}
	return s.sealer.Seal(b)
}

func (s *AccountService) openAPIKey(sealed []byte) (string, error) {
	raw, err := s.sealer.Open(sealed)
	if err != nil {
		return "", err
	}
	var payload SealedAPIKeyPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}
	return payload.APIKey, nil
}

func (s *AccountService) toAccountDTO(ctx context.Context, rec AccountRecord) (protocol.Account, error) {
	actors, err := s.countAccountActors(ctx, rec.ID)
	if err != nil {
		return protocol.Account{}, err
	}
	var signIn *protocol.AccountSignIn
	if rec.Credential != protocol.CredentialAPIKey {
		signIn = &protocol.AccountSignIn{
			Email:     rec.SignInEmail,
			SignedOut: rec.SignInSignedOut,
		}
	}
	return protocol.Account{
		ID:         rec.ID,
		Provider:   rec.Provider,
		Name:       rec.Name,
		Credential: rec.Credential,
		BaseURL:    rec.BaseURL,
		SignIn:     signIn,
		Default:    rec.Default,
		Actors:     actors,
		CreatedAt:  rec.CreatedAt,
	}, nil
}

func pendingToDTO(p *pendingSignIn) protocol.SignIn {
	return protocol.SignIn{
		ID:        p.id,
		Provider:  p.providerID,
		Flow:      p.flow,
		URL:       p.url,
		UserCode:  p.userCode,
		Account:   p.accountID,
		ExpiresAt: p.expiresAt,
	}
}

func validateBaseURL(raw *string, allowed bool) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: baseUrl cannot be empty (use null to clear)", kit.ErrInvalidRequest)
	}
	if !allowed {
		return nil, fmt.Errorf("%w: provider does not support custom baseUrl", kit.ErrInvalidRequest)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%w: baseUrl must be a valid http:// or https:// URL", kit.ErrInvalidRequest)
	}
	normalized := strings.TrimRight(trimmed, "/")
	return &normalized, nil
}

func mapProviderError(err error) error {
	var pErr *ProviderError
	if errors.As(err, &pErr) {
		switch pErr.Kind {
		case protocol.FailureNetwork, protocol.FailureOverloaded:
			return fmt.Errorf("%w: %s", kit.ErrUnavailable, pErr.Message)
		case protocol.FailureInvalidRequest:
			return fmt.Errorf("%w: %s", kit.ErrInvalidRequest, pErr.Message)
		default:
			return fmt.Errorf("%w: %s", kit.ErrProviderFailed, pErr.Message)
		}
	}
	return fmt.Errorf("%w: %v", kit.ErrProviderFailed, err)
}
