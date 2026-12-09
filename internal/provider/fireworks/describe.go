package fireworks

import (
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
)

// Description is Fireworks' Responses API (specs/providers/fireworks.md). It has no web search
// and no compaction of its own.
func Description() protocol.Provider {
	return protocol.Provider{
		ID:         "fireworks",
		Name:       "Fireworks",
		Auth:       protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: true},
		Format:     apiFormat,
		CallIDs:    protocol.AnyCallID,
		Compaction: protocol.ProviderCompaction{Mode: protocol.CompactionSummary},
		// It caches on its own, with nothing to ask for: an entry is kept from several minutes
		// to several hours, as busy as it is, and writing it costs nothing more. Its usage says
		// nothing of writes, so its models have no write prices.
		Cache: protocol.ProviderCache{},
		Models: []protocol.ProviderModel{
			model("accounts/fireworks/models/kimi-k3p1-pro", "Kimi K3.1 Pro", fewer, 2, 10, 0.2, protocol.InputImage),
			model("accounts/fireworks/models/deepseek-v4p1-flash-1017", "DeepSeek V4.1 Flash 1017", deepseek, 0.3, 1.2, 0.006, protocol.InputImage),
			model("accounts/fireworks/models/glm-5p3-flash", "GLM 5.3 Flash", fewer, 0.15, 0.5, 0.03, protocol.InputImage),
			model("accounts/fireworks/models/glm-5p3", "GLM 5.3", fewer, 1.4, 4.4, 0.26),
		},
	}
}

// Describe is Fireworks' Responses API.
func (p *Provider) Describe() protocol.Provider { return description }

var description = Description()

// model is one of Fireworks' models. Its reasoning is plain text, sent back as it came and tied
// to nothing.
func model(id, name string, levels protocol.LevelMap, input, output, read float64, takes ...protocol.InputKind) protocol.ProviderModel {
	return protocol.ProviderModel{
		ID: id, Name: name,
		ContextWindow: 1_048_576,
		Input:         append([]protocol.InputKind{protocol.InputText}, takes...),
		Price:         &protocol.ModelPrice{Prices: protocol.Prices{Input: input, Output: output, CacheRead: pricing.FloatPtr(read)}},
		Levels:        levels,
		Reasoning:     protocol.ModelReasoning{Kept: true},
	}
}

// Each model has fewer levels than the engine, so each of the engine's is sent as the nearest it
// has. Kimi K3 and GLM have low, high and max; DeepSeek V4.1 has its own.
var (
	fewer = protocol.LevelMap{
		protocol.ReasoningLow:    "low",
		protocol.ReasoningMedium: "high",
		protocol.ReasoningHigh:   "high",
		protocol.ReasoningXHigh:  "max",
		protocol.ReasoningMax:    "max",
	}
	deepseek = protocol.LevelMap{
		protocol.ReasoningLow:    "low",
		protocol.ReasoningMedium: "high",
		protocol.ReasoningHigh:   "high",
		protocol.ReasoningXHigh:  "high",
		protocol.ReasoningMax:    "max",
	}
)
