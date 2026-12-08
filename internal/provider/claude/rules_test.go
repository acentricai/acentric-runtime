package claude

import (
	"testing"

	"github.com/acentricai/acentric-runtime/internal/provider"
)

func TestPlanRules(t *testing.T) {
	r := ProviderRules()
	if r.ChargedPerToken || !r.NeedsSQLite || !r.SignedOutOnAuthFailure {
		t.Fatalf("a plan: %+v", r)
	}
	m := r.Model("claude-fable-5-2")
	if m.Reasoning.LevelInPlace || m.Reasoning.OnMismatch != provider.MismatchRefused {
		t.Fatalf("Fable 5.2 on a plan: %+v", m.Reasoning)
	}
}
