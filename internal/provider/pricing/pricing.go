// Package pricing implements tiered model pricing estimation shared across LLM providers.
package pricing

import "github.com/acentricai/acentric-runtime/internal/protocol"

// Options customizes cost estimation for a single provider response.
type Options struct {
	Multiplier   float64 // defaults to 1.0 (e.g. 0.5 for OpenAI flex service tier)
	CacheWrite1h int     // subset of usage.CacheWrite written at the longer retention (Anthropic's 1h, OpenAI's 12h)
	// LongWriteOfInput, when not zero, is what a token written at the longer retention costs as
	// a multiple of the input price; otherwise it costs the catalog's CacheWrite1h.
	LongWriteOfInput float64
	WebSearchUSD     float64 // optional per-search fee (e.g. $0.01 for OpenAI hosted search)
	HasWebSearchFee  bool
}

// FloatPtr is a small helper for constructing optional rate fields.
func FloatPtr(v float64) *float64 { return &v }

// ByModel is each model's price, by its ID, for those that have one.
func ByModel(models []protocol.ProviderModel) map[string]*protocol.ModelPrice {
	out := make(map[string]*protocol.ModelPrice, len(models))
	for _, m := range models {
		if m.Price != nil {
			out[m.ID] = m.Price
		}
	}
	return out
}

// Estimate computes estimated USD cost for usage using the highest applicable tier.
// Returns nil if pricing is nil or if billed tokens exist without a configured rate.
func Estimate(usage protocol.Usage, p *protocol.ModelPrice, opts Options) *protocol.Cost {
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

	rates := p.Prices
	for _, tier := range p.Above {
		if usage.TotalInput > tier.InputTokens {
			rates = tier.Prices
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
	longRate := rates.CacheWrite1h
	if opts.LongWriteOfInput > 0 {
		rate := rates.Input * opts.LongWriteOfInput
		longRate = &rate
	}
	hourWriteUSD, ok := partCost(opts.CacheWrite1h, longRate)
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
