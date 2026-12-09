package anthropic

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
)

const (
	fable52  = "claude-fable-5-2"
	opus55   = "claude-opus-5-5"
	sonnet55 = "claude-sonnet-5-5"
	haiku55  = "claude-haiku-5-5"
)

// Description is Anthropic's API (specs/providers/anthropic.md). Every call says drop_block, so
// thinking sent after a change it is bound to is dropped.
func Description() protocol.Provider {
	return protocol.Provider{
		ID:        "anthropic",
		Name:      "Anthropic",
		Auth:      protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: true},
		WebSearch: true,
		Format:    apiFormat,
		CallIDs:   protocol.AnyCallID,
		Compaction: protocol.ProviderCompaction{
			Mode:             protocol.CompactionOlder,
			Readable:         true,
			KeptAtTurnChange: true,
		},
		// Up to where a call marks with cache_control, for as long as the mark's ttl says. Each
		// read keeps the entry for its time again.
		Cache:  protocol.ProviderCache{Marked: true, Chosen: true},
		Models: Models(true, true),
	}
}

// Describe is Anthropic's API.
func (p *Provider) Describe() protocol.Provider { return description }

var description = Description()

// Models are Anthropic's models, as its API and a Claude plan call them (checked with real calls
// on 2026-12-09). Each keeps its thinking from one turn to the next, tied to the instructions,
// the tools and every earlier message. Opus 5.5 is not said to be tied to its account, but is
// taken as tied: that is the safe answer. Each reads the thinking of the models no newer than
// itself.
//
// inPlace says a level is changed by a system message in the conversation; dropsStale says the
// calls say drop_block. Without it, only Fable 5.2 refuses thinking sent after a change.
func Models(inPlace, dropsStale bool) []protocol.ProviderModel {
	model := func(id, name string, price *protocol.ModelPrice, mismatch protocol.Mismatch, reads ...string) protocol.ProviderModel {
		if dropsStale {
			mismatch = protocol.MismatchDropped
		}
		return protocol.ProviderModel{
			ID: id, Name: name,
			ContextWindow: 1_000_000, MaxOutput: 128_000,
			Input:  []protocol.InputKind{protocol.InputText, protocol.InputImage, protocol.InputFile},
			Price:  price,
			Levels: protocol.EachLevel(),
			Reasoning: protocol.ModelReasoning{
				Kept:         true,
				BoundTo:      protocol.BoundToAll,
				OnMismatch:   mismatch,
				ReadableFrom: reads,
				LevelInPlace: inPlace,
			},
		}
	}
	return []protocol.ProviderModel{
		model(fable52, "Claude Fable 5.2", price(prices(8, 40, 0.2)), protocol.MismatchRefused, fable52, opus55, sonnet55, haiku55),
		model(opus55, "Claude Opus 5.5", price(prices(4, 20, 0.2)), protocol.MismatchStale, opus55, sonnet55, haiku55),
		model(sonnet55, "Claude Sonnet 5.5", price(prices(2, 10, 0.1)), protocol.MismatchStale, sonnet55, haiku55),
		// Its long-context price is for the whole call once the prompt is over 100,000 tokens.
		model(haiku55, "Claude Haiku 5.5", price(prices(0.1, 0.5, 0.01), protocol.LongContextPrice{Over: 100_000, Prices: prices(0.5, 2.5, 0.05)}), protocol.MismatchStale, haiku55),
	}
}

// retentions are how long Anthropic keeps a cache entry, `5m` unless a call asks for `1h`, and
// what writing one costs: 1.25 and 2 times the input price.
var retentions = []pricing.Retention{{Name: "5m", TTL: 5 * time.Minute, OfInput: 1.25}, {Name: "1h", TTL: time.Hour, OfInput: 2}}

// multipliers are what each model's price is multiplied by for how a call was served: a batch
// half, kept in the US 1.1 times, fast mode twice. Another tier has no published price.
var multipliers = []protocol.PriceMultiplier{
	{Field: "service_tier", Value: "standard", Times: 1},
	{Field: "service_tier", Value: "batch", Times: 0.5},
	{Field: "inference_geo", Value: "global", Times: 1},
	{Field: "inference_geo", Value: "us", Times: 1.1},
	{Field: "speed", Value: "standard", Times: 1},
	{Field: "speed", Value: "fast", Times: 2},
}

// prices are a model's prices from its input, output and cache read prices.
func prices(input, output, read float64) protocol.Prices {
	return protocol.Prices{Input: input, Output: output, CacheRead: pricing.FloatPtr(read), CacheWrites: pricing.Writes(input, retentions...)}
}

func price(base protocol.Prices, longContext ...protocol.LongContextPrice) *protocol.ModelPrice {
	return &protocol.ModelPrice{Prices: base, LongContext: longContext, Multipliers: multipliers}
}

// Summary is the text of an answer's compaction block: Anthropic's summary, which can be read.
func (p *Provider) Summary(msg protocol.AssistantMessage) (string, bool) {
	return CompactionSummary(msg.Content)
}

// CompactionSummary is the text of the compaction block in an answer's content.
func CompactionSummary(content []map[string]any) (string, bool) {
	for _, block := range content {
		if block["type"] == "compaction" {
			if text, ok := block["content"].(string); ok {
				return text, true
			}
		}
	}
	return "", false
}
