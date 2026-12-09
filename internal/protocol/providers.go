package protocol

import "encoding/json"

// ProviderAuthType distinguishes API-key providers from interactive sign-in providers.
type ProviderAuthType string

const (
	ProviderAuthAPIKey ProviderAuthType = "api_key"
	ProviderAuthSignIn ProviderAuthType = "sign_in"
)

// SignInFlow describes the interactive authentication mechanism for a sign_in provider.
type SignInFlow string

const (
	SignInFlowCallbackURL SignInFlow = "callback_url"
	SignInFlowCode        SignInFlow = "code"
	SignInFlowDeviceCode  SignInFlow = "device_code"
)

// ProviderAuth describes how accounts authenticate with a provider.
type ProviderAuth struct {
	Type          ProviderAuthType `json:"type"`
	CustomBaseURL bool             `json:"customBaseUrl,omitempty"`
	Flow          SignInFlow       `json:"flow,omitempty"`
}

// BillingKind is how a provider's calls are counted. Every call is metered: a plan's too, which
// is priced as the same call through the API would be.
type BillingKind string

const BillingMetered BillingKind = "metered"

// CompactionMode indicates how a provider compacts long conversation histories.
type CompactionMode string

const (
	CompactionOlder   CompactionMode = "older"
	CompactionAll     CompactionMode = "all"
	CompactionInside  CompactionMode = "inside"
	CompactionSummary CompactionMode = "summary"
)

// ProviderCapabilities advertises native provider capabilities.
type ProviderCapabilities struct {
	WebSearch  bool           `json:"webSearch"`
	Compaction CompactionMode `json:"compaction"`
}

// ProviderModel describes a known model in a provider's catalog.
type ProviderModel struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ContextWindow   int    `json:"contextWindow,omitempty"`
	MaxOutputTokens int    `json:"maxOutputTokens,omitempty"`
	// Input is what it takes: "text", "image", "file".
	Input []string `json:"input"`
	// Price is what its calls cost; nil when it is not known. A call's cost is worked out from it.
	Price *ModelPrice `json:"price,omitempty"`
}

// ModelPrice is a model's prices, in US dollars a million tokens.
type ModelPrice struct {
	Prices
	// LongContext are dearer prices, lowest first, each for the whole of a call whose prompt is
	// over its Over.
	LongContext []LongContextPrice `json:"longContext,omitempty"`
	// Multipliers multiply the whole of a call's cost, by what its answer says of how it was
	// served.
	Multipliers []PriceMultiplier `json:"multipliers,omitempty"`
}

// Prices are a million tokens' prices. A kind of token with no price makes a call that has
// some of it unpriced.
type Prices struct {
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
	// CacheRead is a token read from the cache.
	CacheRead *float64 `json:"cacheRead,omitempty"`
	// CacheWrites are a token written to the cache, at each retention the model has; the first
	// is the one a call has when it asks for none.
	CacheWrites []CacheWritePrice `json:"cacheWrites,omitempty"`
}

// CacheWritePrice is a token written to the cache to be kept for a retention.
type CacheWritePrice struct {
	// Retention is the retention's name, as a call asks for it: "5m", "1h", "30m", "12h".
	Retention string `json:"retention"`
	// TTL is how long, in milliseconds, an entry is kept after it was last written or read.
	TTL   int64   `json:"ttl"`
	Price float64 `json:"price"`
}

// LongContextPrice is the prices of the whole of a call whose prompt is over Over tokens.
type LongContextPrice struct {
	Over int `json:"over"`
	Prices
}

// PriceMultiplier multiplies a call's cost when its answer's Field says Value, for an answer
// served from From (Unix milliseconds; 0 for always). Of the multipliers for the same Field and
// Value, the one with the latest From not after the answer applies. An answer whose Field says
// a value none of the model's multipliers names has no cost; one that does not say it is
// multiplied by 1.
type PriceMultiplier struct {
	Field string  `json:"field"`
	Value string  `json:"value"`
	Times float64 `json:"times"`
	From  int64   `json:"from,omitempty"`
}

// Provider is the read-only metadata returned by GET /v1/providers.
type Provider struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Auth         ProviderAuth         `json:"auth"`
	Billing      BillingKind          `json:"billing"`
	Capabilities ProviderCapabilities `json:"capabilities"`
	Models       []ProviderModel      `json:"models"`
}

// ProviderListResponse is returned by GET /v1/providers.
type ProviderListResponse struct {
	Items []Provider `json:"items"`
}

// CredentialKind identifies the sealed credential shape stored for an account.
type CredentialKind string

const (
	CredentialAPIKey      CredentialKind = "api_key"
	CredentialAccessToken CredentialKind = "access_token"
	CredentialLocalSignIn CredentialKind = "local_sign_in"
)

// AccountSignIn holds non-sensitive identity/status metadata for sign-in accounts.
type AccountSignIn struct {
	Email     *string `json:"email"`
	SignedOut string  `json:"signedOut,omitempty"`
}

// Account is the public API shape of a configured provider account (never includes credentials).
type Account struct {
	ID         string         `json:"id"`
	Provider   string         `json:"provider"`
	Name       string         `json:"name"`
	Credential CredentialKind `json:"credential"`
	BaseURL    *string        `json:"baseUrl"`
	SignIn     *AccountSignIn `json:"signIn"`
	Default    bool           `json:"default"`
	Actors     int            `json:"actors"`
	CreatedAt  int64          `json:"createdAt"`
}

// AccountListResponse is returned by GET /v1/accounts.
type AccountListResponse struct {
	Items      []Account `json:"items"`
	NextCursor *string   `json:"nextCursor"`
}

// OptionalString distinguishes omitted JSON fields from explicit null or string values.
type OptionalString struct {
	Set   bool
	Value *string
}

// UnmarshalJSON records presence even when the JSON value is null.
func (o *OptionalString) UnmarshalJSON(data []byte) error {
	o.Set = true
	if string(data) == "null" {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

// CreateAccountRequest is the body of POST /v1/accounts.
type CreateAccountRequest struct {
	Provider string  `json:"provider"`
	Name     string  `json:"name"`
	APIKey   string  `json:"apiKey"`
	BaseURL  *string `json:"baseUrl,omitempty"`
	Default  bool    `json:"default,omitempty"`
}

// UpdateAccountRequest is the body of PATCH /v1/accounts/{account}.
type UpdateAccountRequest struct {
	Name    *string        `json:"name,omitempty"`
	APIKey  *string        `json:"apiKey,omitempty"`
	BaseURL OptionalString `json:"baseUrl"`
	Default *bool          `json:"default,omitempty"`
}

// SignIn represents a pending interactive authentication flow.
type SignIn struct {
	ID        string     `json:"id"`
	Provider  string     `json:"provider"`
	Flow      SignInFlow `json:"flow"`
	URL       string     `json:"url"`
	UserCode  *string    `json:"userCode"`
	Account   *string    `json:"account"`
	ExpiresAt int64      `json:"expiresAt"`
}

// StartSignInRequest is the body of POST /v1/sign-ins.
type StartSignInRequest struct {
	Provider string `json:"provider,omitempty"`
	Name     string `json:"name,omitempty"`
	Default  bool   `json:"default,omitempty"`
	Account  string `json:"account,omitempty"`
}

// CompleteSignInRequest is the body of POST /v1/sign-ins/{signIn}/complete.
type CompleteSignInRequest struct {
	URL  string `json:"url,omitempty"`
	Code string `json:"code,omitempty"`
}

// Reasoning specifies the abstract reasoning effort requested for a model turn.
type Reasoning string

const (
	ReasoningLow    Reasoning = "low"
	ReasoningMedium Reasoning = "medium"
	ReasoningHigh   Reasoning = "high"
	ReasoningXHigh  Reasoning = "xhigh"
	ReasoningMax    Reasoning = "max"
)

// FailureKind classifies normalized provider errors for uniform retry/backoff handling.
type FailureKind string

const (
	FailureAuth           FailureKind = "auth"
	FailureRateLimit      FailureKind = "rate_limit"
	FailureOverloaded     FailureKind = "overloaded"
	FailureContextLength  FailureKind = "context_length"
	FailureInvalidRequest FailureKind = "invalid_request"
	FailureNetwork        FailureKind = "network"
	// FailureStaleReasoning: the provider refused reasoning sent back to it, because what came
	// before it is no longer what it was produced after.
	FailureStaleReasoning FailureKind = "stale_reasoning"
	FailureOther          FailureKind = "other"
)

// CostSource indicates whether a call's cost was reported by the provider or estimated.
type CostSource string

const (
	CostReported  CostSource = "reported"
	CostEstimated CostSource = "estimated"
)

// Cost records USD cost and provenance for a single model call.
type Cost struct {
	USD    float64    `json:"usd"`
	Source CostSource `json:"source"`
}

// Usage records token, search, latency, and cost metrics for a single model call.
type Usage struct {
	TotalInput  int   `json:"totalInput"`
	Input       int   `json:"input"`
	CacheRead   int   `json:"cacheRead"`
	CacheWrite  int   `json:"cacheWrite"`
	Output      int   `json:"output"`
	Reasoning   int   `json:"reasoning"`
	WebSearches int   `json:"webSearches"`
	DurationMs  int64 `json:"durationMs"`
	Cost        *Cost `json:"cost"`
}

// ToolCall represents a normalized model-emitted tool invocation.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// AssistantView is the provider-neutral projection extracted from a native AssistantMessage.
type AssistantView struct {
	Text      string     `json:"text"`
	Reasoning string     `json:"reasoning,omitempty"`
	ToolCalls []ToolCall `json:"toolCalls,omitempty"`
}

// AssistantMessage stores a provider-native assistant turn verbatim for lossless replay.
type AssistantMessage struct {
	Role string `json:"role"`
	// ID is the provider's own name for this answer, for a provider that keeps a session of its
	// own (Claude, on a plan): the place in its session the answer is, which a session that was
	// stopped is put back to.
	ID                string           `json:"id,omitempty"`
	Provider          string           `json:"provider"`
	API               string           `json:"api"`
	Model             string           `json:"model"`
	Content           []map[string]any `json:"content"`
	PromptFingerprint string           `json:"promptFingerprint,omitempty"`
	// Tokens is what the call that wrote this answer took in and gave out, as its provider
	// counted: how large the conversation was when it was answered.
	Tokens int `json:"tokens,omitempty"`
}
