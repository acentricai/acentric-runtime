// Package provider is what the engine knows of each provider and each of its models, declared
// once by the provider's adapter and read by the harness from nowhere else
// (specs/providers/properties.md). It holds data and the rules worked out from it, and imports
// only protocol, so the harness can read it without knowing any provider.
package provider

import (
	"regexp"
	"slices"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Rules is what a provider declares of itself ([ProviderRules]).
type Rules struct {
	// Format is the shape its answers are kept in, such as "anthropic-messages".
	Format string
	// CallIDs is what a tool call ID it is sent must match; another provider's IDs that do not
	// are given new ones.
	CallIDs *regexp.Regexp
	// ChargedPerToken says its calls cost money by the token; false for a plan, whose use is a
	// share of a subscription.
	ChargedPerToken bool
	// NeedsSQLite says it keeps sign-ins or sessions only one SQLite server can hold.
	NeedsSQLite bool
	// RenewBefore is how long before an access token ends that it is renewed; zero when its
	// accounts have no access token to renew.
	RenewBefore time.Duration
	// SignedOutOnAuthFailure says a call refused as unauthorised means the account's sign-in
	// has ended, and it is kept signed out until it is signed in to again.
	SignedOutOnAuthFailure bool
	Compaction             CompactionRules
	// Cache is how it keeps what it was sent, for a later call that starts the same.
	Cache CacheRules
	// Models are its models' rules, by the catalog's IDs.
	Models []ModelRules
	// Other is the rules of a model it has that is not in Models.
	Other ModelRules
}

// ModelRules is what a provider declares of one of its models ([ModelRules]).
type ModelRules struct {
	ID string
	// MaxInput is the most tokens it reads, when less than its context window.
	MaxInput  int
	Levels    LevelMap
	Reasoning ReasoningRules
}

// LevelMap is what each of the engine's reasoning levels is sent as. An empty value sends none.
type LevelMap map[protocol.Reasoning]string

// Binding is a part of a call that a model's reasoning can be bound to.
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

// BoundToAll is what a model that binds its reasoning to everything a call is made with is
// bound to.
var BoundToAll = []Binding{BindsInstructions, BindsTools, BindsWebSearch, BindsAccount}

// Mismatch is what a provider does with reasoning sent after a change it is bound to.
type Mismatch string

const (
	// MismatchRefused is a failure: stale_reasoning.
	MismatchRefused Mismatch = "refused"
	// MismatchDropped is that the reasoning is thrown away without a word.
	MismatchDropped Mismatch = "dropped"
	// MismatchStale is that the provider may refuse it, or let the model read it as if nothing
	// changed.
	MismatchStale Mismatch = "stale"
)

// ReasoningRules is what a model's reasoning needs to stay good ([ReasoningRules]).
type ReasoningRules struct {
	// Kept says it is sent back with each answer and the model uses it.
	Kept bool
	// BoundTo is what it is tied to: after one of these changes, what came before is no good.
	BoundTo []Binding
	// OnMismatch is what the provider does with reasoning sent after such a change.
	OnMismatch Mismatch
	// ReadableFrom are the models whose reasoning it reads after a switch to it; another's it
	// drops, unbilled. Nil when it reads any.
	ReadableFrom []string
	// LevelInPlace says its level can be changed by a message in the conversation, keeping the
	// reasoning.
	LevelInPlace bool
	// ToolsInPlace says tools can be added to it by a message in the conversation, and taken
	// from what it may call by the call's own choice of tools, keeping the reasoning.
	ToolsInPlace bool
}

// CompactionRules is how a provider's conversations are made shorter, besides its mode
// ([CompactionRules]).
type CompactionRules struct {
	// Summary is the text of what its compaction left in an answer, when it can be read, so
	// another provider can be sent it as a summary. Nil when it cannot be.
	Summary func(content []map[string]any) (string, bool)
	// KeptAtTurnChange says the part kept after its compaction starts where the model's turn
	// and another's change over.
	KeptAtTurnChange bool
}

// AnyCallID is what most providers take as a tool call ID, and Anthropic's rule.
var AnyCallID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Model is the rules of one of the provider's models: its own, or Other.
func (r Rules) Model(id string) ModelRules {
	for _, m := range r.Models {
		if m.ID == id {
			return m
		}
	}
	other := r.Other
	other.ID = id
	return other
}

// Binds says whether the model's reasoning is bound to a part of its calls.
// InputLimit is the most tokens the model reads, of a context window of the given size.
func (m ModelRules) InputLimit(contextWindow int) int {
	if m.MaxInput > 0 && m.MaxInput < contextWindow {
		return m.MaxInput
	}
	return contextWindow
}

func (m ModelRules) Binds(b Binding) bool {
	return slices.Contains(m.Reasoning.BoundTo, b)
}

// Level is what a reasoning level is sent as; empty when it sends none.
func (m ModelRules) Level(r protocol.Reasoning) string {
	return m.Levels[r]
}

// Each is the level map that sends every level as itself.
func Each() LevelMap {
	return LevelMap{
		protocol.ReasoningLow:    "low",
		protocol.ReasoningMedium: "medium",
		protocol.ReasoningHigh:   "high",
		protocol.ReasoningXHigh:  "xhigh",
		protocol.ReasoningMax:    "max",
	}
}

// TakesCallID says whether a tool call ID can be sent to the provider as it is.
func (r Rules) TakesCallID(id string) bool {
	pattern := r.CallIDs
	if pattern == nil {
		pattern = AnyCallID
	}
	return pattern.MatchString(id)
}

// SummaryOf is the text of what the provider's compaction left in an answer, when it can be
// read.
func (r Rules) SummaryOf(msg protocol.AssistantMessage) (string, bool) {
	if r.Compaction.Summary == nil {
		return "", false
	}
	return r.Compaction.Summary(msg.Content)
}

// DearerAbove is the input tokens over which a model's every token costs more, where its price
// says so and its calls are charged by the token; zero otherwise.
func (r Rules) DearerAbove(m protocol.ProviderModel) int {
	if !r.ChargedPerToken || m.Price == nil || len(m.Price.Above) == 0 {
		return 0
	}
	return m.Price.Above[0].InputTokens
}

// Reads says whether a model reads the reasoning another model wrote.
func (m ModelRules) Reads(model string) bool {
	return m.Reasoning.ReadableFrom == nil || slices.Contains(m.Reasoning.ReadableFrom, model)
}

// CacheRules is how a provider keeps what a call sent, so that a later call that starts the
// same reads it at the cached price ([CacheRules]).
type CacheRules struct {
	// Retentions are how long it can be asked to keep what it caches, the default first.
	Retentions []CacheRetention
	// Marked says a call says where what it caches ends; otherwise the provider decides.
	Marked bool
	// Chosen says a call can ask for any of Retentions, by its name, with
	// GenerateRequest.CacheRetention; otherwise every call has the first.
	Chosen bool
}

// CacheRetention is one length of time a provider keeps what it caches, and what writing to
// the cache costs for it ([CacheRetention]).
type CacheRetention struct {
	// Name is how a call asks for it, such as "1h"; empty for one that cannot be asked for.
	Name string
	// TTL is how long an entry is kept after it was last written or read; zero when the
	// provider says no time.
	TTL time.Duration
	// Write is what a token written to the cache costs, as a multiple of the model's input
	// price at the call's size; 1 when writing costs no more than reading it uncached.
	Write float64
}

// DefaultRetention is the retention a call has when it asks for none.
func (c CacheRules) DefaultRetention() CacheRetention {
	if len(c.Retentions) == 0 {
		return CacheRetention{Write: 1}
	}
	return c.Retentions[0]
}

// Retention is the retention a call asks for by name.
func (c CacheRules) Retention(name string) (CacheRetention, bool) {
	for _, r := range c.Retentions {
		if r.Name == name {
			return r, true
		}
	}
	return CacheRetention{}, false
}
