package openai

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/provider"
)

// ModelRules are the catalog's models' rules (specs/providers/openai.md, checked with real
// calls on 2026-12-09). The 6.2 models drop reasoning after a change to the prefix of what
// they are sent: the developer message that holds the instructions, or the tools. Terra and Luna
// keep it. Each reads the reasoning of only some others after a switch.
// inPlace says a level and tools change in place, by an item in the conversation: a plan's
// calls take neither.
func ModelRules(inPlace bool) []provider.ModelRules {
	model := func(id string, bound []provider.Binding, reads ...string) provider.ModelRules {
		r := provider.ModelRules{
			ID: id,
			// Of a context of 1,050,000 tokens, each reads at most 922,000: a call of 921,006 is
			// read, and one of 923,006 is refused.
			MaxInput: 922_000,
			Levels:   provider.Each(),
			Reasoning: provider.ReasoningRules{
				Kept:         true,
				BoundTo:      bound,
				ReadableFrom: reads,
				LevelInPlace: inPlace,
				ToolsInPlace: inPlace,
			},
		}
		if len(bound) > 0 {
			r.Reasoning.OnMismatch = provider.MismatchDropped
		}
		return r
	}
	return []provider.ModelRules{
		model("gpt-6.2-astra", provider.BoundToAll, "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-luna"),
		model("gpt-6.2-sol", provider.BoundToAll, "gpt-6.2-sol", "gpt-6-luna"),
		model("gpt-6.1-terra", nil, "gpt-6.1-terra", "gpt-6-luna"),
		model("gpt-6-luna", nil, "gpt-6-luna"),
	}
}

// OtherModel is the rules of a model that is not in the catalog: a newer one, and the newer
// ones all bind their reasoning.
func OtherModel(inPlace bool) provider.ModelRules {
	return provider.ModelRules{
		Levels: provider.Each(),
		Reasoning: provider.ReasoningRules{
			Kept:         true,
			BoundTo:      provider.BoundToAll,
			OnMismatch:   provider.MismatchDropped,
			LevelInPlace: inPlace,
			ToolsInPlace: inPlace,
		},
	}
}

// ProviderRules is what OpenAI is declared to do. What its compaction leaves is sealed, and
// cannot be read.
func ProviderRules() provider.Rules {
	return provider.Rules{
		Format:          apiFormat,
		CallIDs:         provider.AnyCallID,
		ChargedPerToken: true,
		Cache:           Cache,
		Models:          ModelRules(true),
		Other:           OtherModel(true),
	}
}

// Rules is what OpenAI is declared to do.
func (p *Provider) Rules() provider.Rules { return rules }

var rules = ProviderRules()

// Cache is how OpenAI caches: on its own, up to the end of the newest message it can, for 30
// minutes, or 12 hours when prompt_cache_options.ttl says "12h".
var Cache = provider.CacheRules{
	Chosen: true,
	Retentions: []provider.CacheRetention{
		{Name: "30m", TTL: 30 * time.Minute, Write: 1.25},
		{Name: "12h", TTL: 12 * time.Hour, Write: 2.5},
	},
}
