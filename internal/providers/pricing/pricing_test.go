package pricing

import (
	"math"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestEstimateLongContextWritesMultipliersAndWebSearch(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	price := &protocol.ModelPrice{
		Prices: protocol.Prices{
			Input:       3,
			Output:      15,
			CacheRead:   FloatPtr(0.3),
			CacheWrites: Writes(3, Retention{"5m", 5 * time.Minute, 1.25}, Retention{"1h", time.Hour, 2}),
		},
		LongContext: []protocol.LongContextPrice{
			{
				Over: 200_000,
				Prices: protocol.Prices{
					Input:       6,
					Output:      22.5,
					CacheRead:   FloatPtr(0.6),
					CacheWrites: Writes(6, Retention{"5m", 5 * time.Minute, 1.25}, Retention{"1h", time.Hour, 2}),
				},
			},
		},
		Multipliers: []protocol.PriceMultiplier{
			{Field: "service_tier", Value: "priority", Times: 2, From: t0.UnixMilli()},
			{Field: "service_tier", Value: "priority", Times: 1.5, From: t1.UnixMilli()},
		},
	}

	// Standard context + mixed cache writes (5m + 1h) + time-versioned multiplier + web search.
	u := protocol.Usage{
		TotalInput:  100_000,
		Input:       50_000, // 0.05M * 3 = 0.15
		CacheRead:   30_000, // 0.03M * 0.3 = 0.009
		CacheWrite:  20_000, // 10k @ 1h (6/M = 0.06) + 10k remainder @ 5m (3.75/M = 0.0375) = 0.0975
		Output:      10_000, // 0.01M * 15 = 0.15
		WebSearches: 2,      // 2 * 0.01 = 0.02 (not multiplied by tier)
	}
	cost := Estimate(u, price, Options{
		Served:          map[string]string{"service_tier": "priority", "ignored_field": "x"},
		ServedAt:        t1.Add(time.Hour),
		Writes:          map[string]int{"1h": 10_000},
		WebSearchUSD:    0.01,
		HasWebSearchFee: true,
	})
	want := (0.15+0.009+0.0975+0.15)*1.5 + 0.02
	if cost == nil || math.Abs(cost.USD-want) > 1e-9 {
		t.Fatalf("Estimate = %+v, want %.6f", cost, want)
	}

	// Long context tier (> 200k total input) switches rates.
	lc := Estimate(protocol.Usage{TotalInput: 250_000, Input: 250_000, Output: 100_000}, price, Options{})
	wantLC := 0.25*6 + 0.1*22.5
	if lc == nil || math.Abs(lc.USD-wantLC) > 1e-9 {
		t.Fatalf("long-context Estimate = %+v, want %.6f", lc, wantLC)
	}

	// Unknown served tier value returns nil (unpriceable).
	if got := Estimate(u, price, Options{
		Served: map[string]string{"service_tier": "unknown-tier"}, ServedAt: t1,
	}); got != nil {
		t.Fatalf("expected nil cost for unknown service_tier, got %+v", got)
	}
}
