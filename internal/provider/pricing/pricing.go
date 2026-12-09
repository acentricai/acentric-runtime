// Package pricing works out what a call cost, from its usage and its model's price.
package pricing

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
)

// Options is what one answer says beyond its usage.
type Options struct {
	// Served is what the answer says of how it was served, by the field that says it
	// (`service_tier`, `speed`, `inference_geo`); nil for a provider whose answers say nothing
	// of it, and the model's multipliers then do not apply.
	Served map[string]string
	// ServedAt is when it was served; zero is now.
	ServedAt time.Time
	// Writes are the tokens of the usage's cache writes at each retention, by its name. Those
	// not among them were written at the model's first retention.
	Writes          map[string]int
	WebSearchUSD    float64 // what one search of the provider's own web search costs
	HasWebSearchFee bool
}

// FloatPtr is a small helper for constructing optional rate fields.
func FloatPtr(v float64) *float64 { return &v }

// ByModel is each model's price, by its ID, for those that have one.
func ByModel(models []provider.Model) map[string]*protocol.ModelPrice {
	out := make(map[string]*protocol.ModelPrice, len(models))
	for _, m := range models {
		if m.Price != nil {
			out[m.ID] = m.Price
		}
	}
	return out
}

// Writes are a model's cache write prices, the first retention's kept for TTL, at the given
// multiples of the input price: Writes(2, ("5m", 5*time.Minute, 1.25), ("1h", time.Hour, 2)).
func Writes(input float64, retentions ...Retention) []protocol.CacheWritePrice {
	out := make([]protocol.CacheWritePrice, len(retentions))
	for i, r := range retentions {
		out[i] = protocol.CacheWritePrice{Retention: r.Name, TTL: r.TTL.Milliseconds(), Price: input * r.OfInput}
	}
	return out
}

// Retention is a cache retention a provider keeps, with what writing at it costs as a multiple
// of the input price.
type Retention struct {
	Name    string
	TTL     time.Duration
	OfInput float64
}

// Estimate is what a call cost: its usage at its model's prices, the long-context ones where its
// prompt is over their size, times the multipliers for how it was served. It is nil when there
// is no price, when a kind of token it has has no price, or when it was served in a way the
// model has no multiplier for.
func Estimate(usage protocol.Usage, p *protocol.ModelPrice, opts Options) *protocol.Cost {
	if p == nil {
		return nil
	}
	mult, ok := Multiplier(p.Multipliers, opts.Served, opts.ServedAt)
	if !ok {
		return nil
	}

	rates := p.Prices
	for _, tier := range p.LongContext {
		if usage.TotalInput > tier.Over {
			rates = tier.Prices
		}
	}

	readUSD, ok := partCost(usage.CacheRead, rates.CacheRead)
	if !ok {
		return nil
	}
	writeUSD, ok := writesCost(usage.CacheWrite, opts.Writes, rates.CacheWrites)
	if !ok {
		return nil
	}

	total := (perMillion(usage.Input, rates.Input) +
		perMillion(usage.Output, rates.Output) +
		readUSD + writeUSD) * mult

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

// Multiplier is what a call's cost is multiplied by for how it was served: the product, over
// each field the multipliers name, of the one for the value the answer says, the latest whose
// From is not after when it was served. A field the answer does not say is 1. A value none of
// them names has no price, and false.
func Multiplier(ms []protocol.PriceMultiplier, served map[string]string, at time.Time) (float64, bool) {
	if served == nil || len(ms) == 0 {
		return 1, true
	}
	if at.IsZero() {
		at = time.Now()
	}
	atMs := at.UnixMilli()
	fields := map[string]bool{}
	for _, m := range ms {
		fields[m.Field] = true
	}
	mult := 1.0
	for field := range fields {
		value := served[field]
		if value == "" {
			continue
		}
		var chosen *protocol.PriceMultiplier
		for i := range ms {
			m := &ms[i]
			if m.Field != field || m.Value != value || m.From > atMs {
				continue
			}
			if chosen == nil || m.From > chosen.From {
				chosen = m
			}
		}
		if chosen == nil {
			return 0, false
		}
		mult *= chosen.Times
	}
	return mult, true
}

// writesCost is the cost of a call's cache writes: those at each retention the answer names at
// its price, the rest at the first retention's.
func writesCost(total int, at map[string]int, prices []protocol.CacheWritePrice) (float64, bool) {
	if total == 0 {
		return 0, true
	}
	usd, rest := 0.0, total
	for name, tokens := range at {
		if tokens == 0 {
			continue
		}
		price, ok := writePrice(prices, name)
		if !ok || tokens > rest {
			return 0, false
		}
		usd += perMillion(tokens, price)
		rest -= tokens
	}
	if rest > 0 {
		if len(prices) == 0 {
			return 0, false
		}
		usd += perMillion(rest, prices[0].Price)
	}
	return usd, true
}

func writePrice(prices []protocol.CacheWritePrice, name string) (float64, bool) {
	for _, p := range prices {
		if p.Retention == name {
			return p.Price, true
		}
	}
	return 0, false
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
