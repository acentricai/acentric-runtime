package openai

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
)

// What real calls showed on 2026-12-09 (specs/providers/openai.md).
func TestRulesAreWhatCallsShowed(t *testing.T) {
	r := ProviderRules()
	bound := map[string]bool{"gpt-6.2-astra": true, "gpt-6.2-sol": true, "gpt-6.1-terra": false, "gpt-6-luna": false}
	reads := map[string][]string{
		"gpt-6.2-astra": {"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-luna"},
		"gpt-6.2-sol":   {"gpt-6.2-sol", "gpt-6-luna"},
		"gpt-6.1-terra": {"gpt-6.1-terra", "gpt-6-luna"},
		"gpt-6-luna":    {"gpt-6-luna"},
	}
	for _, m := range CatalogModels() {
		rules := r.Model(m.ID)
		if rules.Binds(provider.BindsInstructions) != bound[m.ID] || rules.Binds(provider.BindsTools) != bound[m.ID] {
			t.Errorf("%s bound to %v", m.ID, rules.Reasoning.BoundTo)
		}
		if !slices.Equal(rules.Reasoning.ReadableFrom, reads[m.ID]) {
			t.Errorf("%s reads %v, want %v", m.ID, rules.Reasoning.ReadableFrom, reads[m.ID])
		}
		if rules.InputLimit(m.ContextWindow) != 922_000 {
			t.Errorf("%s reads %d of %d", m.ID, rules.InputLimit(m.ContextWindow), m.ContextWindow)
		}
		if rules.Level(protocol.ReasoningLow) != "low" || !rules.Reasoning.LevelInPlace {
			t.Errorf("%s: levels %v", m.ID, rules.Levels)
		}
	}
	if !r.Model("gpt-7").Binds(provider.BindsAccount) {
		t.Fatal("a newer model is taken as bound")
	}
	if _, ok := r.SummaryOf(protocol.AssistantMessage{Content: []map[string]any{{"type": "compaction", "content": "x"}}}); ok {
		t.Fatal("OpenAI's compaction is sealed")
	}
}

// Each model keeps a cache for 30m or 12h, the first unless a call asks, and a write costs
// 1.25 or 2.5 times the input price, at every size of call.
func TestEachModelKeepsItsCache(t *testing.T) {
	want := []struct {
		name string
		ttl  time.Duration
		of   float64
	}{{"30m", 30 * time.Minute, 1.25}, {"12h", 12 * time.Hour, 2.5}}
	for _, m := range CatalogModels() {
		prices := []protocol.Prices{m.Price.Prices}
		for _, tier := range m.Price.LongContext {
			prices = append(prices, tier.Prices)
		}
		for _, p := range prices {
			if len(p.CacheWrites) != len(want) {
				t.Fatalf("%s: writes %+v", m.ID, p.CacheWrites)
			}
			for i, w := range want {
				got := p.CacheWrites[i]
				if got.Retention != w.name || got.TTL != w.ttl.Milliseconds() || math.Abs(got.Price-p.Input*w.of) > 1e-9 {
					t.Errorf("%s: input %v, write %+v", m.ID, p.Input, got)
				}
			}
		}
	}
}
