package anthropic

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
)

// What real calls showed on 2026-12-09 (specs/providers/anthropic.md).
func TestRulesAreWhatCallsShowed(t *testing.T) {
	r := ProviderRules()
	reads := map[string][]string{
		fable52:  {fable52, opus55, sonnet55, haiku55},
		opus55:   {opus55, sonnet55, haiku55},
		sonnet55: {sonnet55, haiku55},
		haiku55:  {haiku55},
	}
	for _, m := range CatalogModels() {
		rules := r.Model(m.ID)
		if rules.Reasoning.OnMismatch != provider.MismatchDropped {
			t.Errorf("%s: after a change %q, want it dropped", m.ID, rules.Reasoning.OnMismatch)
		}
		if !slices.Equal(rules.Reasoning.ReadableFrom, reads[m.ID]) {
			t.Errorf("%s reads %v, want %v", m.ID, rules.Reasoning.ReadableFrom, reads[m.ID])
		}
		for _, b := range provider.BoundToAll {
			if !rules.Binds(b) {
				t.Errorf("%s is not bound to %s", m.ID, b)
			}
		}
		if !rules.Reasoning.LevelInPlace || rules.Level(protocol.ReasoningMax) != "max" {
			t.Errorf("%s: levels %v, in place %v", m.ID, rules.Levels, rules.Reasoning.LevelInPlace)
		}
	}
	if !r.ChargedPerToken || r.NeedsSQLite || !r.Compaction.KeptAtTurnChange {
		t.Fatalf("provider rules: %+v", r)
	}
}

func TestCompactionSummary(t *testing.T) {
	text, ok := CompactionSummary([]map[string]any{{"type": "thinking"}, {"type": "compaction", "content": "S", "signature": "x"}})
	if !ok || text != "S" {
		t.Fatal("a compaction block's content is its summary")
	}
	if _, ok := CompactionSummary([]map[string]any{{"type": "compaction", "content": nil}}); ok {
		t.Fatal("a block with no summary has none")
	}
}

// Without drop_block, as Claude Code calls, only Fable 5.2 refuses thinking sent after a change.
func TestRulesWithoutDropBlock(t *testing.T) {
	want := map[string]provider.Mismatch{fable52: provider.MismatchRefused, opus55: provider.MismatchStale, sonnet55: provider.MismatchStale, haiku55: provider.MismatchStale}
	for _, m := range ModelRules(false, false) {
		if m.Reasoning.OnMismatch != want[m.ID] {
			t.Errorf("%s: after a change %q, want %q", m.ID, m.Reasoning.OnMismatch, want[m.ID])
		}
	}
	if OtherModel(false, false).Reasoning.OnMismatch != provider.MismatchStale {
		t.Error("a model not in the catalog may read stale thinking")
	}
}

// Each model keeps a cache for 5m or 1h, the first unless a call asks, and a write costs
// 1.25 or 2 times the input price, at every size of call.
func TestEachModelKeepsItsCache(t *testing.T) {
	want := []struct {
		name string
		ttl  time.Duration
		of   float64
	}{{"5m", 5 * time.Minute, 1.25}, {"1h", time.Hour, 2}}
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
