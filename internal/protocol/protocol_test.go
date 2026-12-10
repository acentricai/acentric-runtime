package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretRedaction(t *testing.T) {
	const raw = "sk-super-secret-value-123"
	s := NewSecret(raw)

	if s.IsEmpty() || s.Expose() != raw {
		t.Fatalf("unexpected Secret state: empty=%v expose=%q", s.IsEmpty(), s.Expose())
	}
	if !NewSecret("").IsEmpty() {
		t.Fatal("expected empty Secret to report IsEmpty()=true")
	}

	// String, GoString, MarshalText, MarshalJSON, and slog must never leak raw.
	if got := fmt.Sprintf("%s", s); got != "[REDACTED]" {
		t.Fatalf("String() = %q, want [REDACTED]", got)
	}
	if got := fmt.Sprintf("%#v", s); got != "[REDACTED]" {
		t.Fatalf("GoString() = %q, want [REDACTED]", got)
	}
	if b, err := s.MarshalText(); err != nil || string(b) != "[REDACTED]" {
		t.Fatalf("MarshalText() = (%q, %v), want [REDACTED]", b, err)
	}
	if b, err := json.Marshal(struct{ Key Secret }{Key: s}); err != nil || strings.Contains(string(b), raw) {
		t.Fatalf("MarshalJSON leaked or failed: %q, err=%v", b, err)
	}
	var logBuf bytes.Buffer
	slog.New(slog.NewTextHandler(&logBuf, nil)).Info("check", "secret", s)
	if strings.Contains(logBuf.String(), raw) || !strings.Contains(logBuf.String(), "[REDACTED]") {
		t.Fatalf("slog output unexpected: %q", logBuf.String())
	}
}

func TestKeyScopeAndPermissions(t *testing.T) {
	validScopes := []KeyScope{
		{Kind: ScopeEngine},
		{Kind: ScopeAgent, Agent: "ag_1"},
		{Kind: ScopeActor, Actor: "act_1"},
	}
	for _, sc := range validScopes {
		if err := sc.Validate(); err != nil {
			t.Errorf("expected valid scope %+v, got %v", sc, err)
		}
	}

	invalidScopes := []KeyScope{
		{Kind: ScopeEngine, Agent: "ag_1"},
		{Kind: ScopeAgent},
		{Kind: ScopeAgent, Agent: "ag_1", Actor: "act_1"},
		{Kind: ScopeActor},
		{Kind: ScopeActor, Agent: "ag_1", Actor: "act_1"},
		{Kind: "bogus"},
	}
	for _, sc := range invalidScopes {
		if err := sc.Validate(); err == nil {
			t.Errorf("expected error for invalid scope %+v", sc)
		}
	}

	// Empty permission request resolves to scope defaults; duplicates are removed.
	perms, err := ResolvePermissions(ScopeActor, nil)
	if err != nil || len(perms) == 0 {
		t.Fatalf("ResolvePermissions(actor, nil) = (%v, %v)", perms, err)
	}
	dedup, err := ResolvePermissions(ScopeAgent, []Permission{PermActorsRead, PermActorsRead, PermUsageRead})
	if err != nil || len(dedup) != 2 {
		t.Fatalf("expected 2 deduplicated permissions, got %v (err=%v)", dedup, err)
	}
	// Out-of-scope permission must be rejected.
	if _, err := ResolvePermissions(ScopeActor, []Permission{PermOpsManage}); err == nil {
		t.Fatal("expected ops:manage to be rejected for actor scope")
	}
}

func TestPrincipalAuthorization(t *testing.T) {
	owner := Principal{Kind: PrincipalOwner}
	if !owner.CanEngine(PermOpsManage) || !owner.CanAgent(PermAgentsDeploy, "ag_1") || !owner.CanActor(PermActorsSend, "ag_1", "act_1") {
		t.Fatal("owner must have full access")
	}

	sys := Principal{Kind: PrincipalSystem}
	if sys.CanEngine(PermOpsManage) || sys.CanAgent(PermAgentsRead, "ag_1") || sys.CanActor(PermActorsRead, "ag_1", "act_1") {
		t.Fatal("system principal must not pass API authorization checks")
	}

	actorKey := Principal{
		Kind:        PrincipalKey,
		Scope:       &KeyScope{Kind: ScopeActor, Actor: "act_1"},
		Permissions: []Permission{PermActorsRead, PermActorsSend},
	}
	if !actorKey.CanActor(PermActorsSend, "ag_1", "act_1") {
		t.Fatal("actor key should access its own actor with granted perm")
	}
	if actorKey.CanActor(PermActorsStop, "ag_1", "act_1") {
		t.Fatal("actor key must not use ungranted permission")
	}
	if actorKey.CanActor(PermActorsSend, "ag_1", "act_2") {
		t.Fatal("actor key must not access a different actor")
	}
	if actorKey.CanAgent(PermActorsRead, "ag_1") || actorKey.CanEngine(PermActorsRead) {
		t.Fatal("actor key must not escalate to agent or engine scope")
	}

	agentKey := Principal{
		Kind:        PrincipalKey,
		Scope:       &KeyScope{Kind: ScopeAgent, Agent: "ag_1"},
		Permissions: []Permission{PermActorsRead},
	}
	if !agentKey.CanActor(PermActorsRead, "ag_1", "act_any") || agentKey.CanActor(PermActorsRead, "ag_2", "act_any") {
		t.Fatal("agent key must only access actors belonging to its own agent")
	}

	// Malformed principals with empty scope target must fail closed on empty IDs.
	emptyAgentKey := Principal{Kind: PrincipalKey, Scope: &KeyScope{Kind: ScopeAgent}, Permissions: []Permission{PermActorsRead}}
	emptyActorKey := Principal{Kind: PrincipalKey, Scope: &KeyScope{Kind: ScopeActor}, Permissions: []Permission{PermActorsRead}}
	if emptyAgentKey.CanAgent(PermActorsRead, "") || emptyAgentKey.CanActor(PermActorsRead, "", "act_1") || emptyActorKey.CanActor(PermActorsRead, "ag_1", "") {
		t.Fatal("malformed key with empty scope target must fail closed")
	}
}

func TestCustomJSONCodecs(t *testing.T) {
	// OptionalString distinguishes omitted vs null vs value.
	type patch struct {
		Name OptionalString `json:"name"`
	}
	var p1, p2, p3 patch
	if err := json.Unmarshal([]byte(`{}`), &p1); err != nil || p1.Name.Set {
		t.Fatalf("omitted: got %+v err=%v", p1.Name, err)
	}
	if err := json.Unmarshal([]byte(`{"name":null}`), &p2); err != nil || !p2.Name.Set || p2.Name.Value != nil {
		t.Fatalf("null: got %+v err=%v", p2.Name, err)
	}
	if err := json.Unmarshal([]byte(`{"name":"bot"}`), &p3); err != nil || !p3.Name.Set || p3.Name.Value == nil || *p3.Name.Value != "bot" {
		t.Fatalf("value: got %+v err=%v", p3.Name, err)
	}
	if b, err := json.Marshal(p2); err != nil || string(b) != `{"name":null}` {
		t.Fatalf("OptionalString marshal null = %q (err=%v)", b, err)
	}
	if b, err := json.Marshal(p3); err != nil || string(b) != `{"name":"bot"}` {
		t.Fatalf("OptionalString marshal value = %q (err=%v)", b, err)
	}

	// MachineAgents: "*" vs explicit list, nil marshals as [], invalid strings fail.
	var ma MachineAgents
	if raw, err := json.Marshal(ma); err != nil || string(raw) != "[]" {
		t.Fatalf("empty MachineAgents marshaled as %q (err=%v), want []", raw, err)
	}
	if err := json.Unmarshal([]byte(`"*"`), &ma); err != nil || !ma.Allows("ag_any") {
		t.Fatalf("wildcard MachineAgents failed: %+v err=%v", ma, err)
	}
	if raw, err := json.Marshal(ma); err != nil || string(raw) != `"*"` {
		t.Fatalf("wildcard marshal = %q (err=%v)", raw, err)
	}
	if err := json.Unmarshal([]byte(`["ag_1"]`), &ma); err != nil || !ma.Allows("ag_1") || ma.Allows("ag_2") {
		t.Fatalf("list MachineAgents failed: %+v err=%v", ma, err)
	}
	if err := json.Unmarshal([]byte(`"all"`), &ma); err == nil {
		t.Fatal("expected error for invalid MachineAgents string")
	}

	// ModelReasoning marshals nil BoundTo as [] instead of null.
	raw, err := json.Marshal(ModelReasoning{})
	if err != nil || !strings.Contains(string(raw), `"boundTo":[]`) {
		t.Fatalf("ModelReasoning marshal = %q (err=%v), want boundTo:[]", raw, err)
	}
}

func TestProviderAndModelHelpers(t *testing.T) {
	model := ProviderModel{
		ID:            "m-1",
		ContextWindow: 200_000,
		MaxInput:      128_000,
		Price: &ModelPrice{
			Prices: Prices{
				Input:  3,
				Output: 15,
				CacheWrites: []CacheWritePrice{
					{Retention: "5m", TTL: 300_000, Price: 3.75},
					{Retention: "1h", TTL: 3_600_000, Price: 6.0},
				},
			},
			LongContext: []LongContextPrice{{Over: 200_000}, {Over: 100_000}},
		},
		Reasoning: ModelReasoning{ReadableFrom: []string{"m-1", "m-0"}},
	}

	if got := model.InputLimit(); got != 128_000 {
		t.Fatalf("InputLimit() = %d, want 128000", got)
	}
	if !model.Reads("m-0") || model.Reads("m-other") {
		t.Fatal("Reads() did not respect ReadableFrom allowlist")
	}
	if !(ProviderModel{}).Reads("any-model") {
		t.Fatal("nil ReadableFrom must allow reading any model's reasoning")
	}

	if r, ok := model.Retention(""); !ok || r.Retention != "5m" {
		t.Fatalf("default Retention(\"\") = (%+v, %v), want 5m", r, ok)
	}
	if r, ok := model.Retention("1h"); !ok || r.Price != 6.0 {
		t.Fatalf("Retention(\"1h\") = (%+v, %v), want price 6.0", r, ok)
	}
	if _, ok := model.Retention("24h"); ok {
		t.Fatal("expected unknown retention to return false")
	}

	apiProv := Provider{ID: "api", Plan: false, Models: []ProviderModel{model}}
	planProv := Provider{ID: "plan", Plan: true, Models: []ProviderModel{model}}
	if apiProv.DearerAbove(model) != 100_000 {
		t.Fatalf("API DearerAbove = %d, want 100000", apiProv.DearerAbove(model))
	}
	if planProv.DearerAbove(model) != 0 {
		t.Fatalf("Plan DearerAbove = %d, want 0 (subscriptions don't compact early for price)", planProv.DearerAbove(model))
	}
}
