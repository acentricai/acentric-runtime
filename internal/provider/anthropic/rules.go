package anthropic

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/provider"
)

// The catalog's models, as they read each other's thinking after a switch
// (specs/providers/anthropic.md, checked with real calls on 2026-12-09).
const (
	fable52  = "claude-fable-5-2"
	opus55   = "claude-opus-5-5"
	sonnet55 = "claude-sonnet-5-5"
	haiku55  = "claude-haiku-5-5"
)

// ModelRules are the catalog's models' rules. Each keeps its thinking from one turn to the next
// and ties it to the instructions, the tools and every earlier message. Opus 5.5 is not said to
// be bound to its account, but is taken as bound: that is the safe answer.
//
// Thinking sent after a change is dropped when the calls say drop_block. Without it, only
// Fable 5.2 refuses it; the others may read it as if nothing changed.
func ModelRules(levelInPlace, dropsStale bool) []provider.ModelRules {
	model := func(id string, mismatch provider.Mismatch, reads ...string) provider.ModelRules {
		if dropsStale {
			mismatch = provider.MismatchDropped
		}
		return provider.ModelRules{
			ID:     id,
			Levels: provider.Each(),
			Reasoning: provider.ReasoningRules{
				Kept:         true,
				BoundTo:      provider.BoundToAll,
				OnMismatch:   mismatch,
				ReadableFrom: reads,
				LevelInPlace: levelInPlace,
			},
		}
	}
	return []provider.ModelRules{
		model(fable52, provider.MismatchRefused, fable52, opus55, sonnet55, haiku55),
		model(opus55, provider.MismatchStale, opus55, sonnet55, haiku55),
		model(sonnet55, provider.MismatchStale, sonnet55, haiku55),
		model(haiku55, provider.MismatchStale, haiku55),
	}
}

// OtherModel is the rules of a model that is not in the catalog: a newer one, and the newer
// ones all bind their thinking.
func OtherModel(levelInPlace, dropsStale bool) provider.ModelRules {
	mismatch := provider.MismatchStale
	if dropsStale {
		mismatch = provider.MismatchDropped
	}
	return provider.ModelRules{
		Levels: provider.Each(),
		Reasoning: provider.ReasoningRules{
			Kept:         true,
			BoundTo:      provider.BoundToAll,
			OnMismatch:   mismatch,
			LevelInPlace: levelInPlace,
		},
	}
}

// ProviderRules is what Anthropic is declared to do.
func ProviderRules() provider.Rules {
	return provider.Rules{
		Format:          apiFormat,
		CallIDs:         provider.AnyCallID,
		ChargedPerToken: true,
		Compaction: provider.CompactionRules{
			Summary:          CompactionSummary,
			KeptAtTurnChange: true,
		},
		Cache: Cache,
		// Every call says drop_block.
		Models: ModelRules(true, true),
		Other:  OtherModel(true, true),
	}
}

// Rules is what Anthropic is declared to do.
func (p *Provider) Rules() provider.Rules { return rules }

var rules = ProviderRules()

// CompactionSummary is the text of an answer's compaction block: Anthropic's summary, which can
// be read.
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

// Cache is how Anthropic caches: up to where a call marks with cache_control, for five
// minutes, or an hour when the mark says ttl "1h". Each read keeps the entry for its time again.
var Cache = provider.CacheRules{
	Marked: true,
	Chosen: true,
	Retentions: []provider.CacheRetention{
		{Name: "5m", TTL: 5 * time.Minute, Write: 1.25},
		{Name: "1h", TTL: time.Hour, Write: 2},
	},
}
