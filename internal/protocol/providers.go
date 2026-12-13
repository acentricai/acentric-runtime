package protocol

import (
	"encoding/json"
	"slices"
)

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

// InputKind is a kind of input a model takes.
type InputKind string

const (
	InputText  InputKind = "text"
	InputImage InputKind = "image"
	InputFile  InputKind = "file"
	InputAudio InputKind = "audio"
	InputVideo InputKind = "video"
)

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

// Provider is a provider and its models: everything the engine knows of it and acts on, as its
// adapter describes it once (specs/providers/types.md). GET /v1/providers returns it as it is.
type Provider struct {
	ID   string       `json:"id"`
	Name string       `json:"name"`
	Auth ProviderAuth `json:"auth"`
	// Plan says its calls are paid by a subscription, not by the token. They are still priced as
	// the API would price them, and recorded in usage; a dearer long-context price does not make
	// it compact earlier (DearerAbove). Only a server on SQLite turns one on
	// (providers.ValidateProviderStorage).
	Plan bool `json:"plan"`
	// WebSearch says it searches the web itself; otherwise an agent that searches is given the
	// server's search.
	WebSearch bool `json:"webSearch"`
	// Format is the JSON shape its answers are stored in, and each stored answer's. Two
	// providers can share one.
	Format Format `json:"format"`
	// RenewBefore is how many milliseconds before an account's access token ends it is renewed;
	// zero when its accounts have none to renew.
	RenewBefore int64 `json:"renewBefore"`
	// SignedOutOnAuthFailure says a call refused as unauthorised ends the account's sign-in.
	SignedOutOnAuthFailure bool               `json:"signedOutOnAuthFailure"`
	Compaction             ProviderCompaction `json:"compaction"`
	Cache                  ProviderCache      `json:"cache"`
	// Models are the only models an actor of it can be given.
	Models []ProviderModel `json:"models"`
}

// ProviderModel is one of a provider's models.
type ProviderModel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextWindow int    `json:"contextWindow"`
	// MaxInput is the most tokens it reads, when that is less than its context window; zero
	// when it reads the whole window.
	MaxInput int `json:"maxInput"`
	// MaxOutput is the most tokens it writes in one answer; zero when its provider does not say.
	MaxOutput int `json:"maxOutput"`
	// Input is what it takes. A message's images or files go only to a model that takes them.
	Input []InputKind `json:"input"`
	// Price is what its calls cost; nil when that is not known, and its calls have no cost.
	Price *ModelPrice `json:"price"`
	// Levels is what each of the engine's reasoning levels is sent as.
	Levels    LevelMap       `json:"levels"`
	Reasoning ModelReasoning `json:"reasoning"`
}

// LevelMap is what each of the engine's reasoning levels is sent as. A level it has no entry
// for, or an empty one, sends none.
type LevelMap map[Reasoning]string

// EachLevel is the level map that sends every level as itself.
func EachLevel() LevelMap {
	return LevelMap{ReasoningLow: "low", ReasoningMedium: "medium", ReasoningHigh: "high", ReasoningXHigh: "xhigh", ReasoningMax: "max"}
}

// ModelReasoning is what a model does with its reasoning, and what keeps it good.
type ModelReasoning struct {
	Persistent bool `json:"persistent,omitempty"`
	// Kept says its reasoning is sent back to it with each of its answers, and it reasons on
	// from it.
	Kept bool `json:"kept"`
	// BoundTo are what its reasoning is tied to: after one of them changes, the reasoning
	// written before is no longer good.
	BoundTo []Binding `json:"boundTo"`
	// OnMismatch is what the provider does with reasoning sent after such a change; empty when
	// it is bound to nothing.
	OnMismatch Mismatch `json:"onMismatch,omitempty"`
	// ReadableFrom are the models whose reasoning it reads after a switch to it, itself among
	// them; another's is dropped, unbilled. Nil when it reads any model's.
	ReadableFrom []string `json:"readableFrom"`
	// LevelInPlace says its level is changed by a message put into the conversation, which
	// keeps the reasoning; otherwise a new level is sent with each call.
	LevelInPlace bool `json:"levelInPlace"`
	// ToolsInPlace says tools are given to it by a message put into the conversation, and taken
	// away by each call's own choice of what it may call, which keeps the reasoning.
	ToolsInPlace bool `json:"toolsInPlace"`
}

// MarshalJSON writes a model bound to nothing as bound to [], not null.
func (r ModelReasoning) MarshalJSON() ([]byte, error) {
	type plain ModelReasoning
	if r.BoundTo == nil {
		r.BoundTo = []Binding{}
	}
	return json.Marshal(plain(r))
}

// Binding is a part of a call that a model's reasoning can be tied to.
type Binding string

const (
	// BindsInstructions is the system prompt, as sent.
	BindsInstructions Binding = "instructions"
	// BindsTools is the tools offered, by their whole definitions.
	BindsTools Binding = "tools"
	// BindsWebSearch is whether the provider's own web search is offered.
	BindsWebSearch Binding = "webSearch"
	// BindsAccount is the account a call is made with.
	BindsAccount Binding = "account"
)

// BoundToAll is every part of a call a model's reasoning can be tied to.
var BoundToAll = []Binding{BindsInstructions, BindsTools, BindsWebSearch, BindsAccount}

// Mismatch is what a provider does with reasoning sent after a change it is tied to.
type Mismatch string

const (
	// MismatchRefused fails the call: stale_reasoning.
	MismatchRefused Mismatch = "refused"
	// MismatchDropped throws the reasoning away, without a word.
	MismatchDropped Mismatch = "dropped"
	// MismatchStale may refuse it, or let the model read it as if nothing changed.
	MismatchStale Mismatch = "stale"
)

// ProviderCompaction is how a provider's conversations are made shorter.
type ProviderCompaction struct {
	Mode CompactionMode `json:"mode"`
	// Readable says what its own compaction leaves in an answer can be read as text, so that
	// another provider can be sent it as a summary.
	Readable bool `json:"readable"`
	// KeptAtTurnChange says the part kept after its compaction starts where the model's turn
	// and another's change over.
	KeptAtTurnChange bool `json:"keptAtTurnChange"`
}

// CompactionMode is who makes a provider's conversations shorter, and how; and, of a
// compaction, what made it.
type CompactionMode string

const (
	// CompactionOlder is the provider's own compaction, of what comes before the recent part the
	// engine keeps as it is.
	CompactionOlder CompactionMode = "older"
	// CompactionAll is the provider's own compaction, of the whole conversation.
	CompactionAll CompactionMode = "all"
	// CompactionInside is the provider compacting the session it keeps itself, when it decides;
	// the engine never does.
	CompactionInside CompactionMode = "inside"
	// CompactionSummary is the engine writing a summary, with the model, of what comes before
	// the recent part it keeps.
	CompactionSummary CompactionMode = "summary"
)

// ProviderCache is how a provider keeps what a call sent, so that a later call that starts the
// same reads it at the cached price. How long an entry is kept, and what writing it costs, are
// each model's: its price's CacheWrites.
type ProviderCache struct {
	// Marked says each call says where what it caches ends; otherwise the provider decides.
	Marked bool `json:"marked"`
	// Chosen says a call asks for one of its model's retentions by name; otherwise every call
	// has the model's first.
	Chosen bool `json:"chosen"`
}

// Format is the JSON shape a provider's answers are stored in: what an answer's content is,
// read by its shape and not by the provider that wrote it.
type Format string

const (
	FormatAnthropicMessages Format = "anthropic-messages" // Anthropic's and Claude's
	FormatOpenAIResponses   Format = "openai-responses"   // OpenAI's and ChatGPT's
	// FormatFireworksResponses is the Responses API's, with reasoning given as text rather than
	// sealed.
	FormatFireworksResponses Format = "fireworks-responses"
	FormatFake               Format = "fake-v1" // the test provider's
)

// Model is one of the provider's models, by its ID; false when it has none of that ID.
func (p Provider) Model(id string) (ProviderModel, bool) {
	for _, m := range p.Models {
		if m.ID == id {
			return m, true
		}
	}
	return ProviderModel{}, false
}

// DearerAbove is the input tokens over which every token of a model's calls costs more: where
// its price says so and the provider charges by the token. Zero otherwise.
func (p Provider) DearerAbove(m ProviderModel) int {
	if p.Plan || m.Price == nil || len(m.Price.LongContext) == 0 {
		return 0
	}
	lowest := 0
	for _, lc := range m.Price.LongContext {
		if lc.Over > 0 && (lowest == 0 || lc.Over < lowest) {
			lowest = lc.Over
		}
	}
	return lowest
}

// InputLimit is the most tokens the model reads.
func (m ProviderModel) InputLimit() int {
	if m.MaxInput > 0 && m.MaxInput < m.ContextWindow {
		return m.MaxInput
	}
	return m.ContextWindow
}

// Takes says whether the model takes a kind of input.
func (m ProviderModel) Takes(kind InputKind) bool { return slices.Contains(m.Input, kind) }

// Binds says whether the model's reasoning is tied to a part of its calls.
func (m ProviderModel) Binds(b Binding) bool { return slices.Contains(m.Reasoning.BoundTo, b) }

// Level is what a reasoning level is sent as; empty when it sends none.
func (m ProviderModel) Level(r Reasoning) string { return m.Levels[r] }

// Reads says whether the model reads the reasoning another model wrote.
func (m ProviderModel) Reads(model string) bool {
	return m.Reasoning.ReadableFrom == nil || slices.Contains(m.Reasoning.ReadableFrom, model)
}

// Retention is the model's cache retention a call asks for by name, or its first for none;
// false when it has no such retention, or no price to say.
func (m ProviderModel) Retention(name string) (CacheWritePrice, bool) {
	if m.Price == nil || len(m.Price.CacheWrites) == 0 {
		return CacheWritePrice{}, false
	}
	if name == "" {
		return m.Price.CacheWrites[0], true
	}
	for _, r := range m.Price.CacheWrites {
		if r.Retention == name {
			return r, true
		}
	}
	return CacheWritePrice{}, false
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

// MarshalJSON emits JSON null when Value is nil or the JSON string otherwise.
func (o OptionalString) MarshalJSON() ([]byte, error) {
	if o.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*o.Value)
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

type ReasoningMode string

const ReasoningPersistent ReasoningMode = "persistent"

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
	FailureStaleReasoning    FailureKind = "stale_reasoning"
	FailureReasoningDeadline FailureKind = "reasoning_deadline_exceeded"
	FailureOther             FailureKind = "other"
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
	NativeVideo bool            `json:"-"` // Set by the provider codec only, never from a function name.
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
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
	Format            Format           `json:"format"`
	Model             string           `json:"model"`
	Content           []map[string]any `json:"content"`
	PromptFingerprint string           `json:"promptFingerprint,omitempty"`
	// Tokens is what the call that wrote this answer took in and gave out, as its provider
	// counted: how large the conversation was when it was answered.
	Tokens int `json:"tokens,omitempty"`
}
