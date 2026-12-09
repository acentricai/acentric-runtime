package fireworks

import (
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
)

// ProviderRules is what Fireworks is declared to do (specs/providers/fireworks.md). Its models'
// reasoning is plain text, sent back as it came and bound to nothing. Each model has fewer
// levels than the engine, so each of the engine's is sent as the nearest it has.
func ProviderRules() provider.Rules {
	// Kimi K3 and GLM have low, high and max; DeepSeek V4.1 has its own.
	fewer := provider.LevelMap{
		protocol.ReasoningLow:    "low",
		protocol.ReasoningMedium: "high",
		protocol.ReasoningHigh:   "high",
		protocol.ReasoningXHigh:  "max",
		protocol.ReasoningMax:    "max",
	}
	deepseek := provider.LevelMap{
		protocol.ReasoningLow:    "low",
		protocol.ReasoningMedium: "high",
		protocol.ReasoningHigh:   "high",
		protocol.ReasoningXHigh:  "high",
		protocol.ReasoningMax:    "max",
	}
	model := func(id string, levels provider.LevelMap) provider.ModelRules {
		return provider.ModelRules{ID: id, Levels: levels, Reasoning: provider.ReasoningRules{Kept: true}}
	}
	return provider.Rules{
		Format:          apiFormat,
		CallIDs:         provider.AnyCallID,
		ChargedPerToken: true,
		// Fireworks caches on its own, with nothing to ask for: an entry is kept from several
		// minutes to several hours, as busy as it is, and writing it costs nothing more. Its
		// usage says nothing of writes, so its models have no write prices.
		Cache: provider.CacheRules{},
		Models: []provider.ModelRules{
			model("accounts/fireworks/models/kimi-k3p1-pro", fewer),
			model("accounts/fireworks/models/deepseek-v4p1-flash-1017", deepseek),
			model("accounts/fireworks/models/glm-5p3-flash", fewer),
			model("accounts/fireworks/models/glm-5p3", fewer),
		},
		Other: model("", fewer),
	}
}

// Rules is what Fireworks is declared to do.
func (p *Provider) Rules() provider.Rules { return rules }

var rules = ProviderRules()
