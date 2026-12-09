package openai

import (
	"slices"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
)

// Description is OpenAI's API (specs/providers/openai.md). What its compaction leaves is sealed,
// and cannot be read.
func Description() protocol.Provider {
	return protocol.Provider{
		ID:         "openai",
		Name:       "OpenAI",
		Auth:       protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: true},
		WebSearch:  true,
		Format:     apiFormat,
		CallIDs:    protocol.AnyCallID,
		Compaction: protocol.ProviderCompaction{Mode: protocol.CompactionAll},
		// On its own, up to the end of the newest message it can, for as long as
		// prompt_cache_options.ttl says.
		Cache:  protocol.ProviderCache{Chosen: true},
		Models: Models(true),
	}
}

// Describe is OpenAI's API.
func (p *Provider) Describe() protocol.Provider { return description }

var description = Description()

// Models are OpenAI's models, as its API and a ChatGPT plan call them (checked with real calls
// on 2026-12-09). The 6.2 models drop their reasoning after a change to the start of what they
// are sent: the developer message that holds the instructions, or the tools. Terra and Luna keep
// it. Each reads the reasoning of only some others after a switch. Of a context of 1,050,000
// tokens, each reads at most 922,000: a call of 921,006 is read, and one of 923,006 refused.
//
// inPlace says a level and tools change by an item in the conversation: a plan's calls take
// neither.
func Models(inPlace bool) []protocol.ProviderModel {
	model := func(id, name string, price *protocol.ModelPrice, bound []protocol.Binding, reads ...string) protocol.ProviderModel {
		m := protocol.ProviderModel{
			ID: id, Name: name,
			ContextWindow: 1_050_000, MaxInput: 922_000, MaxOutput: 128_000,
			Input:  []protocol.InputKind{protocol.InputText, protocol.InputImage, protocol.InputFile},
			Price:  price,
			Levels: protocol.EachLevel(),
			Reasoning: protocol.ModelReasoning{
				Kept:         true,
				BoundTo:      bound,
				ReadableFrom: reads,
				LevelInPlace: inPlace,
				ToolsInPlace: inPlace,
			},
		}
		if len(bound) > 0 {
			m.Reasoning.OnMismatch = protocol.MismatchDropped
		}
		return m
	}
	return []protocol.ProviderModel{
		model("gpt-6.2-astra", "GPT-6.2 Astra", price(prices(8, 40, 0.4), prices(16, 60, 0.8), fastTiers), protocol.BoundToAll, "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-luna"),
		model("gpt-6.2-sol", "GPT-6.2 Sol", price(prices(2, 10, 0.1), prices(4, 15, 0.2), fastTiers), protocol.BoundToAll, "gpt-6.2-sol", "gpt-6-luna"),
		model("gpt-6.1-terra", "GPT-6.1 Terra", price(prices(1, 5, 0.05), prices(2, 7.5, 0.1), flexTiers), nil, "gpt-6.1-terra", "gpt-6-luna"),
		model("gpt-6-luna", "GPT-6 Luna", price(prices(0.1, 0.5, 0.01), prices(0.2, 0.75, 0.02), flexTiers), nil, "gpt-6-luna"),
	}
}

// price is a model's price: dearer for the whole of a call once its prompt is over 272,000
// tokens, and multiplied by the tier that served it.
func price(base, high protocol.Prices, tiers []protocol.PriceMultiplier) *protocol.ModelPrice {
	return &protocol.ModelPrice{Prices: base, LongContext: []protocol.LongContextPrice{{Over: 272_000, Prices: high}}, Multipliers: tiers}
}

// retentions are how long OpenAI keeps a cache entry, `30m` unless a call asks for `12h`, and
// what writing one costs: 1.25 and 2.5 times the input price.
var retentions = []pricing.Retention{{Name: "30m", TTL: 30 * time.Minute, OfInput: 1.25}, {Name: "12h", TTL: 12 * time.Hour, OfInput: 2.5}}

// prices are a model's prices from its input, output and cache read prices.
func prices(input, output, read float64) protocol.Prices {
	return protocol.Prices{Input: input, Output: output, CacheRead: pricing.FloatPtr(read), CacheWrites: pricing.Writes(input, retentions...)}
}

// The tiers a response's `service_tier` names, and what each multiplies the standard price by.
// A call asked for as priority comes back as "fast". A background answer says "default", and
// not which of its two discounts it had. Astra and Sol take ultrafast, which is three times the
// price until 2027-03-01, Pacific time, and six from then; Terra and Luna take flex, at half.
var (
	standardTiers = []protocol.PriceMultiplier{
		{Field: "service_tier", Value: "default", Times: 1},
		{Field: "service_tier", Value: "priority", Times: 2},
		{Field: "service_tier", Value: "fast", Times: 2},
	}
	fastTiers = append(slices.Clone(standardTiers),
		protocol.PriceMultiplier{Field: "service_tier", Value: "ultrafast", Times: 3},
		protocol.PriceMultiplier{Field: "service_tier", Value: "ultrafast", Times: 6, From: time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC).UnixMilli()},
	)
	flexTiers = append(slices.Clone(standardTiers),
		protocol.PriceMultiplier{Field: "service_tier", Value: "flex", Times: 0.5},
	)
)
