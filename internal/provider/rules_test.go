package provider

import (
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestModelFallsBackToOther(t *testing.T) {
	r := Rules{
		Models: []ModelRules{{ID: "known", Reasoning: ReasoningRules{BoundTo: BoundToAll}}},
		Other:  ModelRules{Levels: Each()},
	}
	if !r.Model("known").Binds(BindsTools) {
		t.Fatal("a model in the catalog has its own rules")
	}
	other := r.Model("newer")
	if other.ID != "newer" || other.Binds(BindsTools) || other.Level(protocol.ReasoningXHigh) != "xhigh" {
		t.Fatalf("a model not in the catalog has Other's rules, under its own ID: %+v", other)
	}
}

func TestTakesCallID(t *testing.T) {
	var r Rules
	for id, want := range map[string]bool{"toolu_01A": true, "call-1": true, "functions.calc:0": false, "": false} {
		if got := r.TakesCallID(id); got != want {
			t.Errorf("TakesCallID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestDearerAboveOnlyWhenChargedPerToken(t *testing.T) {
	m := protocol.ProviderModel{Price: &protocol.ModelPrice{LongContext: []protocol.LongContextPrice{{Over: 100_000}}}}
	if got := (Rules{ChargedPerToken: true}).DearerAbove(m); got != 100_000 {
		t.Fatalf("charged by the token: %d", got)
	}
	if got := (Rules{}).DearerAbove(m); got != 0 {
		t.Fatalf("a plan: %d", got)
	}
	if got := (Rules{ChargedPerToken: true}).DearerAbove(protocol.ProviderModel{}); got != 0 {
		t.Fatalf("no price: %d", got)
	}
}

func TestReads(t *testing.T) {
	m := ModelRules{Reasoning: ReasoningRules{ReadableFrom: []string{"a"}}}
	if !m.Reads("a") || m.Reads("b") {
		t.Fatal("a model reads only those it says")
	}
	if !(ModelRules{}).Reads("b") {
		t.Fatal("a model that names none reads any")
	}
}

func TestSummaryOf(t *testing.T) {
	msg := protocol.AssistantMessage{Content: []map[string]any{{"type": "x"}}}
	if _, ok := (Rules{}).SummaryOf(msg); ok {
		t.Fatal("no summary reader, no summary")
	}
	r := Rules{Compaction: CompactionRules{Summary: func([]map[string]any) (string, bool) { return "s", true }}}
	if s, ok := r.SummaryOf(msg); !ok || s != "s" {
		t.Fatal("the reader's summary")
	}
}
