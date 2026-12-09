package main

import (
	"os"
	"slices"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
	"github.com/acentricai/acentric-runtime/internal/provider/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/provider/claude"
	"github.com/acentricai/acentric-runtime/internal/provider/fireworks"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
)

// Each provider's page has the values its adapter describes: `go run ./tools/providers` writes
// them.
func TestPagesHaveTheValues(t *testing.T) {
	for _, p := range Providers() {
		path := Page("../..", p)
		page, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want, err := WithValues(page, p)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if string(want) != string(page) {
			t.Errorf("%s is behind its adapter: go run ./tools/providers", path)
		}
	}
}

// What a description says an adapter does, the adapter does: a field that needs code of the
// adapter's has it, and code that a field would need has the field.
func TestDescriptionsAreWhatAdaptersDo(t *testing.T) {
	adapters := []core.ModelProvider{(*anthropic.Provider)(nil), (*openai.Provider)(nil), (*chatgpt.Provider)(nil), (*fireworks.Provider)(nil), (*claude.Provider)(nil)}
	for i, adapter := range adapters {
		p := Providers()[i]
		if adapter.Describe().ID != p.ID {
			t.Fatalf("adapter %d describes %s, not %s", i, adapter.Describe().ID, p.ID)
		}
		levelInPlace, toolsInPlace := false, false
		for _, m := range p.Models {
			levelInPlace = levelInPlace || m.Reasoning.LevelInPlace
			toolsInPlace = toolsInPlace || m.Reasoning.ToolsInPlace
		}
		_, changesLevel := adapter.(core.ReasoningChanger)
		_, changesTools := adapter.(core.ToolsChanger)
		_, compacts := adapter.(core.NativeCompactor)
		_, reads := adapter.(core.SummaryReader)
		_, renews := adapter.(core.CredentialRenewer)
		native := p.Compaction.Mode == protocol.CompactionOlder || p.Compaction.Mode == protocol.CompactionAll
		for _, c := range []struct {
			what      string
			said, has bool
		}{
			{"a level in place / ReasoningChanger", levelInPlace, changesLevel},
			{"tools in place / ToolsChanger", toolsInPlace, changesTools},
			{"compaction of its own / NativeCompactor", native, compacts},
			{"a readable compaction / SummaryReader", p.Compaction.Readable, reads},
			{"renewBefore / CredentialRenewer", p.RenewBefore > 0, renews},
		} {
			if c.said != c.has {
				t.Errorf("%s: %s: said %v, has %v", p.ID, c.what, c.said, c.has)
			}
		}
	}
}

// Every model is whole: a window, text among what it takes, every level, and the reasoning of
// itself among what it reads.
func TestModelsAreWhole(t *testing.T) {
	ids := map[string]bool{}
	for _, p := range Providers() {
		if ids[p.ID] {
			t.Errorf("two providers are %s", p.ID)
		}
		ids[p.ID] = true
		if len(p.Models) == 0 || p.CallIDs == "" || p.Format == "" {
			t.Errorf("%s: %d models, callIds %q, format %q", p.ID, len(p.Models), p.CallIDs, p.Format)
		}
		models := map[string]bool{}
		for _, m := range p.Models {
			if models[m.ID] {
				t.Errorf("%s has %s twice", p.ID, m.ID)
			}
			models[m.ID] = true
		}
		for _, m := range p.Models {
			if m.ContextWindow <= 0 || m.Name == "" || !m.Takes(protocol.InputText) {
				t.Errorf("%s %s: window %d, name %q, input %v", p.ID, m.ID, m.ContextWindow, m.Name, m.Input)
			}
			for _, r := range []protocol.Reasoning{protocol.ReasoningLow, protocol.ReasoningMedium, protocol.ReasoningHigh, protocol.ReasoningXHigh, protocol.ReasoningMax} {
				if m.Level(r) == "" {
					t.Errorf("%s %s sends nothing for %s", p.ID, m.ID, r)
				}
			}
			if rf := m.Reasoning.ReadableFrom; rf != nil {
				if !slices.Contains(rf, m.ID) {
					t.Errorf("%s %s does not read its own reasoning", p.ID, m.ID)
				}
				for _, other := range rf {
					if !models[other] {
						t.Errorf("%s %s reads %s, which is not a model of its provider", p.ID, m.ID, other)
					}
				}
			}
			if (len(m.Reasoning.BoundTo) > 0) != (m.Reasoning.OnMismatch != "") {
				t.Errorf("%s %s: bound to %v, on a mismatch %q", p.ID, m.ID, m.Reasoning.BoundTo, m.Reasoning.OnMismatch)
			}
		}
	}
}
