package fireworks

import (
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestLevelsAreTheNearestEachModelHas(t *testing.T) {
	r := ProviderRules()
	want := map[string][5]string{
		"accounts/fireworks/models/deepseek-v4p1-flash-1017": {"low", "high", "high", "high", "max"},
		"accounts/fireworks/models/kimi-k3p1-pro":            {"low", "high", "high", "max", "max"},
		"accounts/fireworks/models/glm-5p3":                  {"low", "high", "high", "max", "max"},
	}
	levels := []protocol.Reasoning{protocol.ReasoningLow, protocol.ReasoningMedium, protocol.ReasoningHigh, protocol.ReasoningXHigh, protocol.ReasoningMax}
	for id, w := range want {
		m := r.Model(id)
		for i, l := range levels {
			if got := m.Level(l); got != w[i] {
				t.Errorf("%s %s = %q, want %q", id, l, got, w[i])
			}
		}
		if len(m.Reasoning.BoundTo) != 0 || !m.Reasoning.Kept {
			t.Errorf("%s: reasoning %+v", id, m.Reasoning)
		}
	}
}
