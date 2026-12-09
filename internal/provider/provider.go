// Package provider is everything the engine knows of a provider and its models
// (specs/providers/types.md). Each adapter describes itself once, as a Provider, and the engine
// reads it from nowhere else: what a field says is what the engine does, and the engine decides
// nothing about a provider beyond it. The package imports only protocol, so the engine can read
// it without knowing any provider.
package provider

import (
	"regexp"
	"slices"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Provider is a provider and its models.
type Provider struct {
	ID   string
	Name string
	Auth protocol.ProviderAuth
	// Plan says its calls are a share of a subscription, not charged by the token. A plan's call
	// still has a cost: what the same call through the API would cost.
	Plan bool
	// WebSearch says it searches the web itself, when an agent asks; otherwise the engine's own
	// search is offered in its place.
	WebSearch bool
	// Format is the shape its answers are stored in, such as "anthropic-messages".
	Format string
	// CallIDs is what a tool call ID it is sent must match; another provider's IDs that do not
	// are sent as new ones. Nil is AnyCallID.
	CallIDs *regexp.Regexp
	// NeedsSQLite says it keeps sign-ins or sessions that only a server on SQLite can hold.
	NeedsSQLite bool
	// RenewBefore is how long before an account's access token ends that it is renewed; zero
	// when its accounts have none to renew.
	RenewBefore time.Duration
	// SignedOutOnAuthFailure says a call refused as unauthorised ends the account's sign-in: the
	// account is signed out until it is signed in to again.
	SignedOutOnAuthFailure bool
	Compaction             Compaction
	Cache                  Cache
	// Models are all the models it can be called with. An actor is given one of them.
	Models []Model
}

// Model is one of a provider's models.
type Model struct {
	ID            string
	Name          string
	ContextWindow int
	// MaxInput is the most tokens it reads, when that is less than its context window; zero
	// when it reads the whole window.
	MaxInput int
	// MaxOutput is the most it writes in one answer; zero when its provider does not say.
	MaxOutput int
	// Input is what it takes. A message's images or files go only to a model that takes them.
	Input []protocol.InputKind
	// Price is what its calls cost; nil when that is not known, and its calls have no cost.
	Price *protocol.ModelPrice
	// Levels is what each of the engine's reasoning levels is sent as.
	Levels    LevelMap
	Reasoning Reasoning
}

// LevelMap is what each of the engine's reasoning levels is sent as. A level it has no entry
// for, or an empty one, sends none.
type LevelMap map[protocol.Reasoning]string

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

// Reasoning is what a model does with its reasoning, and what keeps it good.
type Reasoning struct {
	// Kept says its reasoning is sent back to it with each of its answers, and it reasons on
	// from it.
	Kept bool
	// BoundTo are what its reasoning is tied to: after one of them changes, the reasoning
	// written before is no longer good.
	BoundTo []Binding
	// OnMismatch is what the provider does with reasoning sent after such a change.
	OnMismatch Mismatch
	// ReadableFrom are the models whose reasoning it reads after a switch to it, itself among
	// them; another's is dropped, unbilled. Nil when it reads any model's.
	ReadableFrom []string
	// LevelInPlace says its level is changed by a message put into the conversation, which
	// keeps the reasoning; otherwise a new level is sent with each call.
	LevelInPlace bool
	// ToolsInPlace says tools are given to it by a message put into the conversation, and taken
	// away by each call's own choice of what it may call, which keeps the reasoning.
	ToolsInPlace bool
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

// Compaction is how a provider's conversations are made shorter.
type Compaction struct {
	Mode CompactionMode
	// Readable says what its own compaction leaves in an answer can be read as text, so that
	// another provider can be sent it as a summary. Its adapter is then a core.SummaryReader.
	Readable bool
	// KeptAtTurnChange says the part kept after its compaction starts where the model's turn
	// and another's change over.
	KeptAtTurnChange bool
}

// CompactionMode is who makes a provider's conversations shorter, and how.
type CompactionMode string

const (
	// CompactsOlder is the provider's own compaction, of what comes before the recent part the
	// engine keeps as it is. Its adapter is a core.NativeCompactor.
	CompactsOlder CompactionMode = "older"
	// CompactsAll is the provider's own compaction, of the whole conversation. Its adapter is a
	// core.NativeCompactor.
	CompactsAll CompactionMode = "all"
	// CompactsInside is the provider compacting the session it keeps itself, when it decides;
	// the engine never does.
	CompactsInside CompactionMode = "inside"
	// Summarized is the engine writing a summary, with the model, of what comes before the
	// recent part it keeps.
	Summarized CompactionMode = "summary"
)

// Cache is how a provider keeps what a call sent, so that a later call that starts the same
// reads it at the cached price. How long an entry is kept, and what writing it costs, are each
// model's: its price's CacheWrites.
type Cache struct {
	// Marked says each call says where what it caches ends; otherwise the provider decides.
	Marked bool
	// Chosen says a call asks for one of its model's retentions by name; otherwise every call
	// has the model's first.
	Chosen bool
}

// AnyCallID is what most providers take as a tool call ID.
var AnyCallID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Model is one of the provider's models, by its ID; false when it has none of that ID.
func (p Provider) Model(id string) (Model, bool) {
	for _, m := range p.Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}

// TakesCallID says whether a tool call ID can be sent to the provider as it is.
func (p Provider) TakesCallID(id string) bool {
	pattern := p.CallIDs
	if pattern == nil {
		pattern = AnyCallID
	}
	return pattern.MatchString(id)
}

// DearerAbove is the input tokens over which every token of a model's calls costs more: where
// its price says so and the provider charges by the token. Zero otherwise.
func (p Provider) DearerAbove(m Model) int {
	if p.Plan || m.Price == nil || len(m.Price.LongContext) == 0 {
		return 0
	}
	return m.Price.LongContext[0].Over
}

// API is the provider as GET /v1/providers shows it.
func (p Provider) API() protocol.Provider {
	models := make([]protocol.ProviderModel, len(p.Models))
	for i, m := range p.Models {
		models[i] = protocol.ProviderModel{
			ID:              m.ID,
			Name:            m.Name,
			ContextWindow:   m.ContextWindow,
			MaxOutputTokens: m.MaxOutput,
			Input:           m.Input,
			Price:           m.Price,
		}
	}
	return protocol.Provider{ID: p.ID, Name: p.Name, Auth: p.Auth, WebSearch: p.WebSearch, Models: models}
}

// InputLimit is the most tokens the model reads.
func (m Model) InputLimit() int {
	if m.MaxInput > 0 && m.MaxInput < m.ContextWindow {
		return m.MaxInput
	}
	return m.ContextWindow
}

// Takes says whether the model takes a kind of input.
func (m Model) Takes(kind protocol.InputKind) bool {
	return slices.Contains(m.Input, kind)
}

// Binds says whether the model's reasoning is tied to a part of its calls.
func (m Model) Binds(b Binding) bool {
	return slices.Contains(m.Reasoning.BoundTo, b)
}

// Level is what a reasoning level is sent as; empty when it sends none.
func (m Model) Level(r protocol.Reasoning) string {
	return m.Levels[r]
}

// Reads says whether the model reads the reasoning another model wrote.
func (m Model) Reads(model string) bool {
	return m.Reasoning.ReadableFrom == nil || slices.Contains(m.Reasoning.ReadableFrom, model)
}

// Retention is the model's cache retention a call asks for by name, or its first for none;
// false when it has no such retention, or no price to say.
func (m Model) Retention(name string) (protocol.CacheWritePrice, bool) {
	if m.Price == nil || len(m.Price.CacheWrites) == 0 {
		return protocol.CacheWritePrice{}, false
	}
	if name == "" {
		return m.Price.CacheWrites[0], true
	}
	for _, r := range m.Price.CacheWrites {
		if r.Retention == name {
			return r, true
		}
	}
	return protocol.CacheWritePrice{}, false
}
