package chatgpt

import (
	"testing"
	"time"
)

func TestPlanRules(t *testing.T) {
	r := ProviderRules()
	if r.ChargedPerToken || !r.NeedsSQLite || r.RenewBefore != time.Minute {
		t.Fatalf("a plan: %+v", r)
	}
	if r.Model("gpt-6.2-sol").Reasoning.LevelInPlace {
		t.Fatal("a plan's calls take no level change in place")
	}
}
