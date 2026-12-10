package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

type engineAuditSpy struct {
	mu      sync.Mutex
	actions []string
	details []map[string]any
}

func (a *engineAuditSpy) RecordAudit(_ context.Context, _ protocol.Principal, action, _, _, _ string, details map[string]any) {
	a.mu.Lock()
	a.actions = append(a.actions, action)
	a.details = append(a.details, details)
	a.mu.Unlock()
}

func TestActorRBACExistenceOraclesAndListFilters(t *testing.T) {
	ctx := context.Background()
	store := newMemEngineStore()
	blobs := newMemBlobs()
	bus := newMemBus()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x11}, 32))
	reg := providers.NewRegistry()
	reg.Register(&stubProvider{})

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "stub"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "hi"},
		Inputs:       []protocol.AgentInputDef{{Type: "msg"}},
	}
	digest, _ := blobs.Put(ctx, []byte("// bundle"))
	store.agents["agt_a"] = agents.AgentRecord{ID: "agt_a", Name: "agent-a", ActiveVersion: 1, ActiveDeployID: "dep_a1", LatestVersion: 1, LatestDeployID: "dep_a1"}
	store.deployments["dep_a1"] = agents.DeploymentRecord{ID: "dep_a1", AgentID: "agt_a", Version: 1, Hash: "ha1", BlobDigest: digest, Definition: def}
	store.agents["agt_b"] = agents.AgentRecord{ID: "agt_b", Name: "agent-b", ActiveVersion: 1, ActiveDeployID: "dep_b1", LatestVersion: 1, LatestDeployID: "dep_b1"}
	store.deployments["dep_b1"] = agents.DeploymentRecord{ID: "dep_b1", AgentID: "agt_b", Version: 1, Hash: "hb1", BlobDigest: digest, Definition: def}

	svc := NewActorService(store, blobs, bus, sealer, &stubExecutor{def: def}, reg, func() time.Time { return time.Unix(1700000000, 0) })
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	created, err := svc.CreateActor(ctx, owner, "agent-a", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "stub", ID: "stub-default", Reasoning: protocol.ReasoningMedium},
	})
	if err != nil {
		t.Fatalf("CreateActor: %v", err)
	}
	actorID := created.Actor.ID

	noReadKey := protocol.Principal{Kind: protocol.PrincipalKey, Scope: &protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermUsageRead}}
	agentAKey := protocol.Principal{Kind: protocol.PrincipalKey, Scope: &protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "agt_a"}, Permissions: []protocol.Permission{protocol.PermActorsRead}}
	actorKey := protocol.Principal{Kind: protocol.PrincipalKey, Scope: &protocol.KeyScope{Kind: protocol.ScopeActor, Actor: actorID}, Permissions: []protocol.Permission{protocol.PermActorsRead}}

	// Unauthorized key querying nonexistent agent filter must get ErrForbidden, not empty 200.
	if _, err := svc.ListActors(ctx, noReadKey, ActorListFilter{AgentID: "no-such-agent"}, 50, ""); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("ListActors(noReadKey, nonexistent agent) = %v, want ErrForbidden", err)
	}
	// Agent-scoped key querying nonexistent other agent must get ErrForbidden, not empty 200.
	if _, err := svc.ListActors(ctx, agentAKey, ActorListFilter{AgentID: "no-such-agent"}, 50, ""); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("ListActors(agentAKey, nonexistent agent) = %v, want ErrForbidden", err)
	}
	// Actor-scoped key querying another nonexistent actor must get ErrForbidden (no 404 oracle).
	if _, err := svc.GetActor(ctx, actorKey, "act_nonexistent"); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("GetActor(actorKey, nonexistent) = %v, want ErrForbidden", err)
	}
	// Actor-scoped ListActors must honor filters (e.g. status=working excludes idle actor) and cursor.
	res, err := svc.ListActors(ctx, actorKey, ActorListFilter{Status: string(protocol.ActorWorking)}, 50, "")
	if err != nil || len(res.Items) != 0 {
		t.Fatalf("ListActors(actorKey, status=working) = (%+v, %v), want empty", res, err)
	}
	res, err = svc.ListActors(ctx, actorKey, ActorListFilter{AgentID: "agent-a", Status: string(protocol.ActorIdle)}, 50, "")
	if err != nil || len(res.Items) != 1 || res.Items[0].ID != actorID {
		t.Fatalf("ListActors(actorKey, matching filters) = (%+v, %v)", res, err)
	}
	res, err = svc.ListActors(ctx, actorKey, ActorListFilter{}, 50, "some-cursor")
	if err != nil || len(res.Items) != 0 {
		t.Fatalf("ListActors(actorKey, cursor) = (%+v, %v), want empty", res, err)
	}
}

func TestActorVersionSwitchValidationQuietMCPNoticeAuditAndSSEReplay(t *testing.T) {
	ctx := context.Background()
	store := newMemEngineStore()
	blobs := newMemBlobs()
	bus := newMemBus()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x22}, 32))
	reg := providers.NewRegistry()
	reg.Register(&stubProvider{})

	defV1 := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "stub"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "v1"},
		Inputs:       []protocol.AgentInputDef{{Type: "msg"}},
		MCP:          true,
	}
	defV2NeedsMachine := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "stub"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "v2"},
		Inputs:       []protocol.AgentInputDef{{Type: "msg"}},
		Machine:      true,
	}
	defV3DropsProvider := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "other-provider"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "v3"},
		Inputs:       []protocol.AgentInputDef{{Type: "msg"}},
	}
	digest, _ := blobs.Put(ctx, []byte("// bundle"))
	store.agents["agt_1"] = agents.AgentRecord{ID: "agt_1", Name: "bot", ActiveVersion: 1, ActiveDeployID: "dep_1", LatestVersion: 3, LatestDeployID: "dep_3"}
	store.deployments["dep_1"] = agents.DeploymentRecord{ID: "dep_1", AgentID: "agt_1", Version: 1, Hash: "h1", BlobDigest: digest, Definition: defV1}
	store.deployments["dep_2"] = agents.DeploymentRecord{ID: "dep_2", AgentID: "agt_1", Version: 2, Hash: "h2", BlobDigest: digest, Definition: defV2NeedsMachine}
	store.deployments["dep_3"] = agents.DeploymentRecord{ID: "dep_3", AgentID: "agt_1", Version: 3, Hash: "h3", BlobDigest: digest, Definition: defV3DropsProvider}

	svc := NewActorService(store, blobs, bus, sealer, &stubExecutor{def: defV1}, reg, func() time.Time { return time.Unix(1700000000, 0) })
	audit := &engineAuditSpy{}
	svc.SetAudit(audit)
	woke := 0
	svc.SetWakeHook(func(string) { woke++ })
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	created, err := svc.CreateActor(ctx, owner, "bot", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "stub", ID: "stub-default", Reasoning: protocol.ReasoningMedium},
	})
	if err != nil {
		t.Fatalf("CreateActor: %v", err)
	}
	actorID := created.Actor.ID

	// Switching to v2 (requires machine) on a machineless actor must fail.
	if _, err := svc.UpdateActor(ctx, owner, actorID, protocol.UpdateActorRequest{Version: json.RawMessage("2")}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("UpdateActor(version=2 machine:true) = %v, want ErrInvalidRequest", err)
	}
	// Switching to v3 (drops stub provider) without changing model must fail.
	if _, err := svc.UpdateActor(ctx, owner, actorID, protocol.UpdateActorRequest{Version: json.RawMessage("3")}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("UpdateActor(version=3 incompatible provider) = %v, want ErrInvalidRequest", err)
	}

	// Attaching/removing MCP stays quiet (no wake), records audit without leaking header secrets,
	// and IS drained when DrainPendingInputs runs on the next turn.
	if _, err := svc.UpsertActorMCP(ctx, owner, actorID, "docs", protocol.UpsertMCPRequest{
		URL:     "https://mcp.example.com",
		Headers: map[string]string{"Authorization": "Bearer super-secret-header"},
	}); err != nil {
		t.Fatalf("UpsertActorMCP: %v", err)
	}
	if woke != 0 {
		t.Fatalf("UpsertActorMCP woke idle actor (%d wakes)", woke)
	}
	if err := svc.DeleteActorMCP(ctx, owner, actorID, "docs"); err != nil {
		t.Fatalf("DeleteActorMCP: %v", err)
	}
	drained, err := store.DrainPendingInputs(ctx, actorID, 1700000001000)
	if err != nil || len(drained) != 2 {
		t.Fatalf("DrainPendingInputs quiet MCP notices = (%d, %v), want 2", len(drained), err)
	}
	if strings.Join(audit.actions, ",") != "actor.mcp.set,actor.mcp.delete" {
		t.Fatalf("audit actions = %v, want [actor.mcp.set actor.mcp.delete]", audit.actions)
	}
	for _, det := range audit.details {
		raw, _ := json.Marshal(det)
		if strings.Contains(string(raw), "super-secret-header") {
			t.Fatalf("MCP audit leaked secret header: %s", raw)
		}
	}

	// SendInput rejects empty/whitespace externalId.
	empty := "   "
	if _, err := svc.SendInput(ctx, owner, actorID, protocol.SendInputRequest{Type: "msg", ExternalID: &empty}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("SendInput(empty externalId) = %v, want ErrInvalidRequest", err)
	}

	// SubscribeEvents paginates past 500 messages without truncation.
	for i := 0; i < 520; i++ {
		if _, err := svc.AppendMessage(ctx, actorID, "notice", json.RawMessage(`{"text":"m"}`)); err != nil {
			t.Fatalf("AppendMessage %d: %v", i, err)
		}
	}
	replay, _, unsub, err := svc.SubscribeEvents(ctx, owner, actorID, 0)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}
	defer unsub()
	// 520 message events + 1 trailing status event.
	if len(replay) != 521 || replay[520].Type != "status" || replay[519].Entry.Seq != 520 {
		t.Fatalf("SubscribeEvents replay len=%d, want 521 ending at seq 520", len(replay))
	}

	// TransitionStatus refuses waking an archived actor.
	archived, err := svc.ArchiveActor(ctx, owner, actorID)
	if err != nil || archived.Status != protocol.ActorArchived {
		t.Fatalf("ArchiveActor = (%+v, %v)", archived, err)
	}
	archivedRec, err := store.GetActor(ctx, actorID)
	if err != nil {
		t.Fatalf("GetActor: %v", err)
	}
	if _, err := svc.TransitionStatus(ctx, actorID, archivedRec.Epoch, protocol.ActorWorking, nil); !errors.Is(err, kit.ErrActorArchived) {
		t.Fatalf("TransitionStatus on archived actor = %v, want ErrActorArchived", err)
	}

	// UpsertActorMCP emits a bash/tools-CLI discovery hint on machine:true actors (not searchTools()).
	store.deployments["dep_mach"] = agents.DeploymentRecord{
		ID:      "dep_mach",
		AgentID: "agt_1",
		Version: 2,
		Definition: protocol.AgentDefinition{
			Providers: []protocol.AgentProviderDef{{ID: "stub"}},
			Machine:   true,
			MCP:       true,
		},
	}
	store.actors["act_mach"] = ActorRecord{
		ID:           "act_mach",
		AgentID:      "agt_1",
		DeploymentID: "dep_mach",
		Status:       protocol.ActorIdle,
	}
	if _, err := svc.UpsertActorMCP(ctx, owner, "act_mach", "docs", protocol.UpsertMCPRequest{URL: "https://mcp.example.com"}); err != nil {
		t.Fatalf("UpsertActorMCP(machine): %v", err)
	}
	pending, err := store.DrainPendingInputs(ctx, "act_mach", 0)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 quiet MCP notice, got (%+v, %v)", pending, err)
	}
	if !strings.Contains(string(pending[0].Payload), "tools servers") || strings.Contains(string(pending[0].Payload), "searchTools()") {
		t.Fatalf("machine:true MCP notice gave wrong discovery hint: %s", string(pending[0].Payload))
	}
}
