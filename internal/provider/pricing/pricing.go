// Package pricing implements tiered model pricing estimation shared across LLM providers.
package pricing

import "github.com/acentricai/acentric-runtime/internal/protocol"

// ModelCost holds US dollars per 1,000,000 tokens for a pricing tier.
type ModelCost struct {
	Input        float64
	Output       float64
	CacheRead    *float64
	CacheWrite   *float64
	CacheWrite1h *float64
}

// Tier applies Cost to the entire request once totalInput strictly exceeds AboveInputTokens.
type Tier struct {
	AboveInputTokens int
	Cost             ModelCost
}

// ModelPricing defines base rates and optional long-context tiers (sorted lowest AboveInputTokens first).
type ModelPricing struct {
	Base  ModelCost
	Tiers []Tier
}

// Options customizes cost estimation for a single provider response.
type Options struct {
	Multiplier      float64 // defaults to 1.0 (e.g. 0.5 for OpenAI flex service tier)
	CacheWrite1h    int     // subset of usage.CacheWrite billed at the 1-hour TTL rate
	WebSearchUSD    float64 // optional per-search fee (e.g. $0.01 for OpenAI hosted search)
	HasWebSearchFee bool
}

// FloatPtr is a small helper for constructing optional rate fields.
func FloatPtr(v float64) *float64 { return &v }

// Estimate computes estimated USD cost for usage using the highest applicable tier.
// Returns nil if pricing is nil or if billed tokens exist without a configured rate.
func Estimate(usage protocol.Usage, p *ModelPricing, opts Options) *protocol.Cost {
	if p == nil {
		return nil
	}
	mult := opts.Multiplier
	if mult == 0 {
		mult = 1
	}
	if opts.CacheWrite1h > usage.CacheWrite {
		return nil
	}

	rates := p.Base
	for _, tier := range p.Tiers {
		if usage.TotalInput > tier.AboveInputTokens {
			rates = tier.Cost
		}
	}

	readUSD, ok := partCost(usage.CacheRead, rates.CacheRead)
	if !ok {
		return nil
	}
	shortWriteTokens := usage.CacheWrite - opts.CacheWrite1h
	shortWriteUSD, ok := partCost(shortWriteTokens, rates.CacheWrite)
	if !ok {
		return nil
	}
	hourWriteUSD, ok := partCost(opts.CacheWrite1h, rates.CacheWrite1h)
	if !ok {
		return nil
	}

	total := (perMillion(usage.Input, rates.Input) +
		perMillion(usage.Output, rates.Output) +
		readUSD + shortWriteUSD + hourWriteUSD) * mult

	if usage.WebSearches > 0 {
		if !opts.HasWebSearchFee {
			return nil
		}
		total += float64(usage.WebSearches) * opts.WebSearchUSD
	}

	return &protocol.Cost{
		USD:    total,
		Source: protocol.CostEstimated,
	}
}

func perMillion(tokens int, usdPer1M float64) float64 {
	return (float64(tokens) * usdPer1M) / 1_000_000.0
}

func partCost(tokens int, rate *float64) (float64, bool) {
	if tokens == 0 {
		return 0, true
	}
	if rate == nil {
		return 0, false
	}
	return perMillion(tokens, *rate), true
}
