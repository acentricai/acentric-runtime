package anthropic

import (
	"slices"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
)

// What real calls showed on 2026-12-09 (specs/providers/anthropic.md).
func TestRulesAreWhatCallsShowed(t *testing.T) {
	r := ProviderRules()
	mismatch := map[string]provider.Mismatch{fable52: provider.MismatchRefused, opus55: provider.MismatchStale, sonnet55: provider.MismatchStale, haiku55: provider.MismatchStale}
	reads := map[string][]string{
		fable52:  {fable52, opus55, sonnet55, haiku55},
		opus55:   {opus55, sonnet55, haiku55},
		sonnet55: {sonnet55, haiku55},
		haiku55:  {haiku55},
	}
	for _, m := range CatalogModels() {
		rules := r.Model(m.ID)
		if rules.Reasoning.OnMismatch != mismatch[m.ID] {
			t.Errorf("%s: after a change %q, want %q", m.ID, rules.Reasoning.OnMismatch, mismatch[m.ID])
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
