// Package providers defines Acentric's model provider contracts, provider registry,
// account & sign-in lifecycle service, and session log contracts.
//
// Architectural Law (enforced by tools/lint):
// internal/providers is an independent vertical module. Its root package imports ONLY
// Go stdlib (no database/sql, net/http, os/exec), internal/protocol, and internal/kit.
// Concrete provider adapters live in subpackages (anthropic, openai, fireworks,
// chatgpt, claude, fake) and import only this root package, internal/protocol, and
// internal/kit.
package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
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
	Video      *protocol.VideoResult      `json:"-"`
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

// HasVideo reports whether this request needs the native video tool.
func HasVideo(messages []ConversationMessage) bool {
	for _, m := range messages {
		for _, part := range m.Parts {
			if part.Type == "video" {
				return true
			}
		}
	}
	return false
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
	Credential    protocol.Secret
	BaseURL       string
	Model         string
	SessionID     string
	SystemPrompt  string
	Messages      []ConversationMessage
	Tools         []ToolSpec
	Reasoning     protocol.Reasoning
	ReasoningMode protocol.ReasoningMode
	DeadlineMs    int64 // Guard each attempt against the durable turn cutoff.
	WebSearch     bool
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

// StopReason says why a model stopped. The empty value is StopEnd.
type StopReason string

const (
	StopEnd       StopReason = "stop"
	StopLength    StopReason = "length"
	StopDeadline  StopReason = "reasoning_deadline_exceeded"
	StopToolUse   StopReason = "tool_use"
	StopPauseTurn StopReason = "pause_turn"
	StopRefusal   StopReason = "refusal"
	// StopContentFilter is an answer the provider cut off for what it said.
	StopContentFilter StopReason = "content_filter"
)

// GenerateResult returns the provider-native AssistantMessage plus normalized usage/cost.
type GenerateResult struct {
	DeadlineMs int64 // Absolute provider cutoff, zero when no timing update was returned.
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

// PersistentTurnStarter supplies the native settings update for a fresh turn
// after manual compaction of a completed persistent turn ([HAR-035]).
type PersistentTurnStarter interface {
	PersistentTurnUpdate() map[string]any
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
	Describe() protocol.Provider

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

// ValidateProviderStorage says whether the providers enabled can be run on a storage backend: a
// plan only on SQLite. A plan's terms are for its owner's own use, and a server of one's own is
// one machine on SQLite; a server on Postgres is one set up to serve others, and one that moves
// between machines, each to install a plan's tools again (Claude's Agent SDK). This does not
// enforce the terms, and is not meant to: it keeps a plan out of the deployment that is not for
// it. Each provider is named by its ID.
func ValidateProviderStorage(backend kit.StorageBackend, enabled []protocol.Provider) error {
	if backend == "" {
		backend = kit.StorageSQLite
	}
	if backend == kit.StorageSQLite {
		return nil
	}
	var plans []string
	for _, p := range enabled {
		if p.Plan {
			plans = append(plans, p.ID)
		}
	}
	if len(plans) == 0 {
		return nil
	}
	sort.Strings(plans)
	return fmt.Errorf("%w: plans (%s) are for a server of one's own, on SQLite, and not on %s: a plan is for its owner's use, not for serving others",
		kit.ErrInvalidRequest, strings.Join(plans, ", "), backend)
}

// AccountModelLister reports the subset of supported models offered by an account.
type AccountModelLister interface {
	AccountModels(context.Context, protocol.Secret) ([]protocol.ProviderModel, error)
}
