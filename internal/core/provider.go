package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
)

// ProviderError represents a normalized error returned by any ModelProvider.
type ProviderError struct {
	Kind         protocol.FailureKind
	Message      string
	Retryable    bool
	RetryAfterMs int64
	Recoverable  bool // For sign-in complete: keeps pending sign-in alive so user can retry
}

// RetryAfter is how long the provider said to wait, or 0.
func (e *ProviderError) RetryAfter() time.Duration {
	return time.Duration(e.RetryAfterMs) * time.Millisecond
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("provider %s: %s", e.Kind, e.Message)
}

// ToolSpec describes a callable tool passed into ModelProvider.Generate.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// ConversationMessage represents one turn in a GenerateRequest history.
type ConversationMessage struct {
	Role       string                     `json:"role"` // "user" | "assistant" | "tool" | "native"
	Text       string                     `json:"text,omitempty"`
	Parts      []protocol.ContentPart     `json:"parts,omitempty"`
	ToolCallID string                     `json:"toolCallId,omitempty"`
	ToolName   string                     `json:"toolName,omitempty"`
	IsError    bool                       `json:"isError,omitempty"`
	Assistant  *protocol.AssistantMessage `json:"assistant,omitempty"`
	// Native is a message of the provider's own, sent as it is where it is in the conversation
	// (role "native"): only the provider that wrote it is sent it.
	Native map[string]any `json:"native,omitempty"`
}

// ReasoningChanger is implemented by a provider whose reasoning level can be changed from a
// place in a conversation on ([HAR-033]): ReasoningChange is the message of its own that does,
// put at the conversation's end. The request's own level then stays the one its calls were
// sent with, and what the provider keeps of the conversation stays good. A provider without it
// takes a level only with the request.
type ReasoningChanger interface {
	ReasoningChange(model string, level protocol.Reasoning) map[string]any
}

// ToolsChanger is implemented by a provider whose models can be given tools from a place in a
// conversation on: ToolsChange is the message of its own that adds them, put at the
// conversation's end. The request's own tools then stay those its calls were sent with, and
// GenerateRequest.AllowedTools says which of all of them the model may call, so that what the
// provider keeps of the conversation stays good.
type ToolsChanger interface {
	ToolsChange(model string, tools []ToolSpec) map[string]any
}

// GenerateRequest carries a normalized model invocation to a ModelProvider.
type GenerateRequest struct {
	Credential   protocol.Secret
	BaseURL      string
	Model        string
	SessionID    string
	SystemPrompt string
	Messages     []ConversationMessage
	Tools        []ToolSpec
	Reasoning    protocol.Reasoning
	WebSearch    bool
	// AllowedTools, when not nil, names the only tools the model may call, of Tools and those
	// added in the conversation: none when it is empty. Web search stays as WebSearch says.
	AllowedTools []string
	// CacheRetention names how long the provider is to keep what the call caches: one of its
	// model's retentions, where its Cache.Chosen; empty is the model's first.
	CacheRetention string
	MaxTokens      int
	// Compact asks a provider that compacts "older" or "all" to compact the
	// messages it is sent instead of answering them. Its answer is read with
	// NativeCompactor.Compacted. The rest of the request is the actor's own step, the same
	// instructions and tools, so that the reasoning of the turns around it stays good.
	Compact bool
	// CompactAt is, for a provider that compacts "inside", the size in tokens past which it
	// compacts the conversation it keeps itself. Zero leaves it to the provider.
	CompactAt int
	// Logs is the actor's session log, for a provider that keeps a session of its own and
	// resumes it from what it wrote there. Set on every call of the actor's turn.
	Logs SessionLog
}

// SessionLog is an actor's log of what a provider that keeps a session of its own writes of
// it: named streams of JSON entries, each kept in the order written. It is the actor's, and goes
// with it.
type SessionLog interface {
	Read(ctx context.Context, stream string) ([]json.RawMessage, error)
	Append(ctx context.Context, stream string, entries []json.RawMessage) error
	Replace(ctx context.Context, stream string, entries []json.RawMessage) error
	Streams(ctx context.Context) ([]string, error)
	// Clear drops every stream of the actor's.
	Clear(ctx context.Context) error
}

// SessionKeeper is implemented by a provider that keeps a live session for each actor it
// answers (Claude, on a plan). DropSession stops an actor's, when the actor stops using the
// provider or is deleted; the next call, if any, resumes it from its log.
type SessionKeeper interface {
	DropSession(actorID string)
}

// ProviderCloser is implemented by a provider that holds processes of its own, stopped when the
// server stops.
type ProviderCloser interface {
	Close() error
}

// storeSessionLog is an actor's SessionLog, kept in the store.
type storeSessionLog struct {
	store   Store
	actorID string
}

// ActorSessionLog is the SessionLog of an actor, kept in a store.
func ActorSessionLog(store Store, actorID string) SessionLog {
	return storeSessionLog{store: store, actorID: actorID}
}

func (l storeSessionLog) Read(ctx context.Context, stream string) ([]json.RawMessage, error) {
	return l.store.ReadSessionLog(ctx, l.actorID, stream)
}

func (l storeSessionLog) Append(ctx context.Context, stream string, entries []json.RawMessage) error {
	return l.store.AppendSessionLog(ctx, l.actorID, stream, entries)
}

func (l storeSessionLog) Replace(ctx context.Context, stream string, entries []json.RawMessage) error {
	return l.store.ReplaceSessionLog(ctx, l.actorID, stream, entries)
}

func (l storeSessionLog) Streams(ctx context.Context) ([]string, error) {
	return l.store.SessionLogStreams(ctx, l.actorID)
}

func (l storeSessionLog) Clear(ctx context.Context) error {
	return l.store.ClearSessionLog(ctx, l.actorID)
}

// StopReason says why a model stopped. The empty value is StopEnd.
type StopReason string

const (
	StopEnd       StopReason = "stop"
	StopLength    StopReason = "length"
	StopToolUse   StopReason = "tool_use"
	StopPauseTurn StopReason = "pause_turn"
	StopRefusal   StopReason = "refusal"
	// StopContentFilter is an answer the provider cut off for what it said.
	StopContentFilter StopReason = "content_filter"
)

// GenerateResult returns the provider-native AssistantMessage plus normalized usage/cost.
type GenerateResult struct {
	Message    protocol.AssistantMessage
	Usage      protocol.Usage
	StopReason StopReason
}

// NativeCompactor is implemented by a provider that compacts a conversation itself when asked
// with GenerateRequest.Compact: one whose Compaction.Mode is "older" or "all".
type NativeCompactor interface {
	// Compacted returns an answer to a Compact request with only what stands for the
	// conversation in it, exactly as it came. False when the answer has no such thing, or more
	// than one.
	Compacted(msg protocol.AssistantMessage) (protocol.AssistantMessage, bool)
}

// SummaryReader is implemented by a provider whose own compaction leaves what can be read as
// text (Compaction.Readable), so that another provider can be sent it as a summary.
type SummaryReader interface {
	// Summary is the text of what the provider's compaction left in one of its answers; false
	// when the answer has none.
	Summary(msg protocol.AssistantMessage) (string, bool)
}

// PendingSignInData holds provider-returned interactive sign-in state.
type PendingSignInData struct {
	Flow      protocol.SignInFlow
	URL       string
	UserCode  *string
	ExpiresAt int64
	State     string // Opaque provider-side state
}

// SignInCredential is the sealed credential payload returned on sign-in completion.
type SignInCredential struct {
	Kind    protocol.CredentialKind
	Payload []byte // Serialized secret material (encrypted by AccountService via Sealer)
	Email   *string
}

// ModelProvider is the uniform runtime contract implemented by every LLM backend.
type ModelProvider interface {
	// Describe is the provider and its models: everything the engine knows of it, and acts on.
	Describe() provider.Provider

	// Verification & Sign-In lifecycle
	VerifyAPIKey(ctx context.Context, apiKey protocol.Secret, baseURL string) error
	StartSignIn(ctx context.Context) (PendingSignInData, error)
	CompleteSignIn(ctx context.Context, state string, req protocol.CompleteSignInRequest) (SignInCredential, error)
	AbandonSignIn(ctx context.Context, state string) error
	EndAccount(ctx context.Context, credential []byte) error

	// Generation & cross-provider projection
	Generate(ctx context.Context, req GenerateRequest) (GenerateResult, error)
	Read(msg protocol.AssistantMessage) protocol.AssistantView
	Encode(view protocol.AssistantView, model string) protocol.AssistantMessage
	WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage
}

// SignInReauthProvider is optionally implemented by sign_in providers that reuse
// existing account state (e.g. ChatGPT client_id/subject or Claude home dir) on re-auth.
type SignInReauthProvider interface {
	StartSignInAgain(ctx context.Context, existingCredential []byte) (PendingSignInData, error)
}

// CredentialRenewer is optionally implemented by sign_in providers whose access_token
// credentials expire and must be refreshed transparently before model calls.
type CredentialRenewer interface {
	RenewAccount(ctx context.Context, credential []byte) (SignInCredential, error)
}

// AccessTokenEnvelope is the canonical JSON payload sealed for CredentialAccessToken accounts.
type AccessTokenEnvelope struct {
	AccessToken string          `json:"accessToken"`
	ExpiresAt   int64           `json:"expiresAt,omitempty"`
	Session     json.RawMessage `json:"session,omitempty"`
}

// ProviderRegistry stores enabled ModelProviders indexed by provider ID.
type ProviderRegistry struct {
	mu        sync.RWMutex
	providers map[string]ModelProvider
}

// NewProviderRegistry constructs a registry pre-populated with providers.
func NewProviderRegistry(providers ...ModelProvider) *ProviderRegistry {
	r := &ProviderRegistry{providers: make(map[string]ModelProvider, len(providers))}
	for _, p := range providers {
		r.Register(p)
	}
	return r
}

// Register adds or replaces a provider in the registry.
func (r *ProviderRegistry) Register(p ModelProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[p.Describe().ID] = p
}

// Close stops what each provider holds of its own (see ProviderCloser).
func (r *ProviderRegistry) Close() {
	r.mu.RLock()
	providers := make([]ModelProvider, 0, len(r.providers))
	for _, p := range r.providers {
		providers = append(providers, p)
	}
	r.mu.RUnlock()
	for _, p := range providers {
		if c, ok := p.(ProviderCloser); ok {
			_ = c.Close()
		}
	}
}

// Get returns a provider by ID.
func (r *ProviderRegistry) Get(id string) (ModelProvider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

// SummaryOf is the text of what a provider's compaction left in one of its answers, where
// that provider says it can be read.
func (r *ProviderRegistry) SummaryOf(msg protocol.AssistantMessage) (string, bool) {
	p, ok := r.Get(msg.Provider)
	if !ok {
		return "", false
	}
	return summaryOf(p, msg)
}

// summaryOf is the text of what a provider's compaction left in one of its answers, where it
// can be read.
func summaryOf(p ModelProvider, msg protocol.AssistantMessage) (string, bool) {
	reader, ok := p.(SummaryReader)
	if !ok || !p.Describe().Compaction.Readable {
		return "", false
	}
	return reader.Summary(msg)
}

// ListSpecs returns sorted read-only metadata for all enabled providers.
func (r *ProviderRegistry) ListSpecs() []protocol.Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]protocol.Provider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p.Describe().API())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AccountRefCounter reports active (non-archived) actor references for an account.
type AccountRefCounter interface {
	CountAccountActors(ctx context.Context, accountID string) (int, error)
}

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
}

type sealedAPIKeyPayload struct {
	APIKey string `json:"apiKey"`
}

// AccountService manages LLM provider accounts and unified interactive sign-ins.
type AccountService struct {
	store      Store
	sealer     Sealer
	registry   *ProviderRegistry
	refCounter AccountRefCounter
	audit      AuditRecorder
	now        func() time.Time

	signInMu sync.Mutex
	signIns  map[string]*pendingSignIn
}

// SetAudit attaches an immutable audit recorder for account mutations.
func (s *AccountService) SetAudit(audit AuditRecorder) { s.audit = audit }

// NewAccountService constructs an AccountService.
func NewAccountService(store Store, sealer Sealer, registry *ProviderRegistry, refCounter AccountRefCounter, now func() time.Time) *AccountService {
	if now == nil {
		now = time.Now
	}
	if refCounter == nil {
		refCounter = store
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
		return protocol.Provider{}, fmt.Errorf("%w: provider %q not found", ErrNotFound, id)
	}
	return p.Describe().API(), nil
}

// CreateAccount verifies and creates a new api_key account.
func (s *AccountService) CreateAccount(ctx context.Context, principal protocol.Principal, req protocol.CreateAccountRequest) (protocol.Account, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
	}
	prov, ok := s.registry.Get(req.Provider)
	if !ok {
		return protocol.Account{}, fmt.Errorf("%w: provider %q not found", ErrNotFound, req.Provider)
	}
	spec := prov.Describe()
	if spec.Auth.Type != protocol.ProviderAuthAPIKey {
		return protocol.Account{}, fmt.Errorf("%w: provider %q uses sign_in; use POST /v1/sign-ins", ErrInvalidRequest, req.Provider)
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.Account{}, fmt.Errorf("%w: account name is required", ErrInvalidRequest)
	}
	if strings.TrimSpace(req.APIKey) == "" {
		return protocol.Account{}, fmt.Errorf("%w: apiKey is required", ErrInvalidRequest)
	}

	baseURL, err := validateBaseURL(req.BaseURL, spec.Auth.CustomBaseURL)
	if err != nil {
		return protocol.Account{}, err
	}

	rawURL := ""
	if baseURL != nil {
		rawURL = *baseURL
	}
	if err := prov.VerifyAPIKey(ctx, protocol.NewSecret(req.APIKey), rawURL); err != nil {
		return protocol.Account{}, mapProviderError(err)
	}

	sealed, err := s.sealAPIKey(req.APIKey)
	if err != nil {
		return protocol.Account{}, err
	}

	idHex, err := randomHex(13)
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
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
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
		return protocol.AccountListResponse{}, fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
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
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
	}
	existing, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return protocol.Account{}, err
	}
	prov, ok := s.registry.Get(existing.Provider)
	if !ok {
		return protocol.Account{}, fmt.Errorf("%w: provider %q not available", ErrUnavailable, existing.Provider)
	}
	spec := prov.Describe()

	updated := *existing
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			return protocol.Account{}, fmt.Errorf("%w: account name cannot be empty", ErrInvalidRequest)
		}
		updated.Name = trimmed
	}

	needVerify := false
	var apiKeyToVerify string

	if req.APIKey != nil {
		if existing.Credential != protocol.CredentialAPIKey {
			return protocol.Account{}, fmt.Errorf("%w: cannot set apiKey on a sign-in account", ErrInvalidRequest)
		}
		if strings.TrimSpace(*req.APIKey) == "" {
			return protocol.Account{}, fmt.Errorf("%w: apiKey cannot be empty", ErrInvalidRequest)
		}
		apiKeyToVerify = *req.APIKey
		needVerify = true
	}

	if req.BaseURL.Set {
		if existing.Credential != protocol.CredentialAPIKey {
			return protocol.Account{}, fmt.Errorf("%w: cannot set baseUrl on a sign-in account", ErrInvalidRequest)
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
			return protocol.Account{}, fmt.Errorf("%w: default can only be set to true", ErrInvalidRequest)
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
		return fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
	}
	existing, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	refs, err := s.refCounter.CountAccountActors(ctx, id)
	if err != nil {
		return err
	}
	if refs > 0 {
		return fmt.Errorf("%w: account %q is referenced by %d active actor(s)", ErrConflict, id, refs)
	}
	if err := s.store.DeleteAccount(ctx, id); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, principal, "account.delete", "account", existing.ID, existing.Name, map[string]any{"provider": existing.Provider})
	}
	if existing.Credential != protocol.CredentialAPIKey {
		if prov, ok := s.registry.Get(existing.Provider); ok {
			if raw, err := s.sealer.Open(existing.SealedCredential); err == nil {
				_ = prov.EndAccount(ctx, raw)
			}
		}
	}
	return nil
}

// StartSignIn begins a unified interactive sign-in or re-auth flow.
func (s *AccountService) StartSignIn(ctx context.Context, principal protocol.Principal, req protocol.StartSignInRequest) (protocol.SignIn, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.SignIn{}, fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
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
			return protocol.SignIn{}, fmt.Errorf("%w: re-auth specifies only account", ErrInvalidRequest)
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
			return protocol.SignIn{}, fmt.Errorf("%w: provider and name are required", ErrInvalidRequest)
		}
	}

	prov, ok := s.registry.Get(providerID)
	if !ok {
		return protocol.SignIn{}, fmt.Errorf("%w: provider %q not found", ErrNotFound, providerID)
	}
	spec := prov.Describe()
	if spec.Auth.Type != protocol.ProviderAuthSignIn {
		return protocol.SignIn{}, fmt.Errorf("%w: provider %q does not use sign_in auth", ErrInvalidRequest, providerID)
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

	idHex, err := randomHex(13)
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
		return protocol.SignIn{}, fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
	}
	s.cleanupExpiredSignIns(ctx)

	s.signInMu.Lock()
	p, ok := s.signIns[id]
	s.signInMu.Unlock()
	if !ok {
		return protocol.SignIn{}, fmt.Errorf("%w: sign-in %q not found", ErrNotFound, id)
	}
	return pendingToDTO(p), nil
}

// CompleteSignIn finishes a pending sign-in and creates or updates the sealed Account.
func (s *AccountService) CompleteSignIn(ctx context.Context, principal protocol.Principal, id string, req protocol.CompleteSignInRequest) (protocol.Account, error) {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return protocol.Account{}, fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
	}
	s.cleanupExpiredSignIns(ctx)

	s.signInMu.Lock()
	p, ok := s.signIns[id]
	s.signInMu.Unlock()
	if !ok {
		return protocol.Account{}, fmt.Errorf("%w: sign-in %q not found", ErrNotFound, id)
	}

	prov, ok := s.registry.Get(p.providerID)
	if !ok {
		return protocol.Account{}, fmt.Errorf("%w: provider %q unavailable", ErrUnavailable, p.providerID)
	}

	cred, err := prov.CompleteSignIn(ctx, p.state, req)
	if err != nil {
		var pErr *ProviderError
		if !(errors.As(err, &pErr) && pErr.Recoverable) {
			s.signInMu.Lock()
			delete(s.signIns, id)
			s.signInMu.Unlock()
		}
		return protocol.Account{}, mapProviderError(err)
	}

	sealed, err := s.sealer.Seal(cred.Payload)
	if err != nil {
		return protocol.Account{}, err
	}

	var saved AccountRecord
	if p.accountID != nil {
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
		idHex, err := randomHex(13)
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

	s.signInMu.Lock()
	delete(s.signIns, id)
	s.signInMu.Unlock()

	return s.toAccountDTO(ctx, saved)
}

// CancelSignIn cancels a pending sign-in and notifies the provider via AbandonSignIn.
func (s *AccountService) CancelSignIn(ctx context.Context, principal protocol.Principal, id string) error {
	if !principal.CanEngine(protocol.PermAccountsManage) {
		return fmt.Errorf("%w: requires accounts:manage permission", ErrForbidden)
	}
	s.cleanupExpiredSignIns(ctx)

	s.signInMu.Lock()
	p, ok := s.signIns[id]
	if ok {
		delete(s.signIns, id)
	}
	s.signInMu.Unlock()
	if !ok {
		return fmt.Errorf("%w: sign-in %q not found", ErrNotFound, id)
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

func (s *AccountService) sealAPIKey(raw string) ([]byte, error) {
	b, err := json.Marshal(sealedAPIKeyPayload{APIKey: raw})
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
	var payload sealedAPIKeyPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}
	return payload.APIKey, nil
}

func (s *AccountService) toAccountDTO(ctx context.Context, rec AccountRecord) (protocol.Account, error) {
	actors, err := s.refCounter.CountAccountActors(ctx, rec.ID)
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
		return nil, fmt.Errorf("%w: baseUrl cannot be empty (use null to clear)", ErrInvalidRequest)
	}
	if !allowed {
		return nil, fmt.Errorf("%w: provider does not support custom baseUrl", ErrInvalidRequest)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("%w: baseUrl must be a valid http:// or https:// URL", ErrInvalidRequest)
	}
	normalized := strings.TrimRight(trimmed, "/")
	return &normalized, nil
}

func mapProviderError(err error) error {
	var pErr *ProviderError
	if errors.As(err, &pErr) {
		switch pErr.Kind {
		case protocol.FailureNetwork, protocol.FailureOverloaded:
			return fmt.Errorf("%w: %s", ErrUnavailable, pErr.Message)
		case protocol.FailureInvalidRequest:
			return fmt.Errorf("%w: %s", ErrInvalidRequest, pErr.Message)
		default:
			return fmt.Errorf("%w: %s", ErrProviderFailed, pErr.Message)
		}
	}
	return fmt.Errorf("%w: %v", ErrProviderFailed, err)
}
