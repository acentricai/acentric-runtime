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

// The catalog's write price is the default retention's multiple of the input price, at every
// size of call.
func TestCachePricesAreTheRetentions(t *testing.T) {
	short, long := Cache.DefaultRetention(), Cache.Retentions[1]
	if short.Name != "30m" || short.TTL != 30*time.Minute || short.Write != 1.25 || long.Name != "12h" || long.TTL != 12*time.Hour || long.Write != 2.5 {
		t.Fatalf("OpenAI's cache: %+v", Cache)
	}
	for _, m := range CatalogModels() {
		prices := []protocol.Prices{m.Price.Prices}
		for _, tier := range m.Price.Above {
			prices = append(prices, tier.Prices)
		}
		for _, p := range prices {
			if p.CacheWrite == nil || math.Abs(*p.CacheWrite-p.Input*short.Write) > 1e-9 {
				t.Errorf("%s: input %v, write %v", m.ID, p.Input, p.CacheWrite)
			}
		}
	}
}
