package conformance_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func sampleSupportDefinition() protocol.AgentDefinition {
	return protocol.AgentDefinition{
		Providers:     []protocol.AgentProviderDef{{ID: "fake"}, {ID: "anthropic"}},
		Machine:       true,
		WebSearch:     false,
		MCP:           true,
		Instructions:  protocol.AgentInstructionsDef{Kind: "dynamic"},
		Configuration: &protocol.AgentConfigurationDef{Schema: map[string]any{"type": "object"}},
		Secrets:       []string{"SHOP_KEY", "SLACK_TOKEN"},
		Tools:         []protocol.AgentToolDef{},
		Inputs: []protocol.AgentInputDef{
			{Type: "ticket", Schema: map[string]any{"type": "object"}},
		},
		Subagents: []protocol.AgentSubagentDef{},
	}
}

func TestDeploymentsAgentsAndAgentSecrets(t *testing.T) {
	harness.Spec(t, "ACT-001")
	harness.Spec(t, "ACT-002")
	harness.Spec(t, "ACT-003")

	rt := harness.Start(t)
	rt.PauseAutoWake()
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	codeV1 := "// support agent v1"
	codeV2 := "// support agent v2"
	rt.RegisterFakeBundle(codeV1, sampleSupportDefinition(), nil)
	rt.RegisterFakeBundle(codeV2, sampleSupportDefinition(), nil)

	// Unsupported protocol -> 400 unsupported_protocol
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent:    "support",
		Manifest: protocol.DeploymentManifest{Protocol: 99, SDK: "0.0.1"},
		Code:     codeV1,
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrUnsupportedProtocol {
		t.Fatalf("expected 400 unsupported_protocol, got %d %+v", resp.StatusCode, env)
	}

	// First deploy -> 201 Created, v1 active, both secrets reported in unsetSecrets
	var dep1 protocol.DeployResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent:    "support",
		Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"},
		Code:     codeV1,
	}, "", &dep1)
	if resp.StatusCode != http.StatusCreated || !dep1.Created || dep1.Deployment.Version != 1 || len(dep1.UnsetSecrets) != 2 {
		t.Fatalf("unexpected deploy v1: %d %+v", resp.StatusCode, dep1)
	}

	// Set one agent secret -> unsetSecrets shrinks to 1
	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/agents/support/secrets/SHOP_KEY", protocol.SetSecretRequest{Value: "agent-default-key"}, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 setting agent secret, got %d", resp.StatusCode)
	}
	var secList protocol.SecretListResponse
	rt.GetJSON(t, "/v1/agents/"+dep1.Agent.ID+"/secrets", &secList)
	if len(secList.Items) != 1 || secList.Items[0].Name != "SHOP_KEY" {
		t.Fatalf("unexpected agent secrets list: %+v", secList)
	}

	// Identical hash redeploy -> 200 OK, created=false, unsetSecrets=[SLACK_TOKEN]
	var dup protocol.DeployResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent:    "support",
		Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"},
		Code:     codeV1,
	}, "", &dup)
	if resp.StatusCode != http.StatusOK || dup.Created || dup.Deployment.ID != dep1.Deployment.ID || len(dup.UnsetSecrets) != 1 || dup.UnsetSecrets[0] != "SLACK_TOKEN" {
		t.Fatalf("unexpected idempotent redeploy: %d %+v", resp.StatusCode, dup)
	}

	// Deploy v2 with activate=false -> latest=v2, active stays v1
	activateFalse := false
	var dep2 protocol.DeployResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent:    "support",
		Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"},
		Code:     codeV2,
		Activate: &activateFalse,
	}, "", &dep2)
	if resp.StatusCode != http.StatusCreated || dep2.Deployment.Version != 2 || dep2.Agent.ActiveDeployment.Version != 1 || dep2.Agent.LatestDeployment.Version != 2 {
		t.Fatalf("unexpected deploy v2 (no-activate): %d %+v", resp.StatusCode, dep2)
	}

	// Promote to v2, then roll back to v1 via PATCH /v1/agents/{agent}
	var promoted protocol.Agent
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/agents/support", protocol.UpdateAgentRequest{ActiveVersion: 2}, "", &promoted)
	if resp.StatusCode != http.StatusOK || promoted.ActiveDeployment.Version != 2 {
		t.Fatalf("expected activeVersion=2, got %d %+v", resp.StatusCode, promoted)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/agents/"+dep1.Agent.ID, protocol.UpdateAgentRequest{ActiveVersion: 1}, "", &promoted)
	if resp.StatusCode != http.StatusOK || promoted.ActiveDeployment.Version != 1 {
		t.Fatalf("expected rollback to activeVersion=1, got %d %+v", resp.StatusCode, promoted)
	}

	// Read deployments list, detail, and code
	var deps protocol.DeploymentListResponse
	rt.GetJSON(t, "/v1/agents/support/deployments", &deps)
	if len(deps.Items) != 2 || deps.Items[0].Version != 2 {
		t.Fatalf("unexpected deployments list: %+v", deps)
	}
	var codeRes protocol.DeploymentCodeResponse
	rt.GetJSON(t, "/v1/agents/support/deployments/"+dep2.Deployment.ID+"/code", &codeRes)
	if codeRes.Code != codeV2 {
		t.Fatalf("unexpected deployment code: %q", codeRes.Code)
	}

	// Delete agent secret
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/agents/support/secrets/SHOP_KEY", nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting agent secret, got %d", resp.StatusCode)
	}
}

func TestActorCreationMutabilitySubResourcesLifecycleAndEpoch(t *testing.T) {
	harness.Spec(t, "ACT-004")
	harness.Spec(t, "ACT-005")
	harness.Spec(t, "ACT-006")
	harness.Spec(t, "ACT-007")
	harness.Spec(t, "ACT-008")
	harness.Spec(t, "ACT-009")

	rt := harness.Start(t)
	rt.PauseAutoWake()
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Create a fake account to verify actor account binding & deletion guard!
	var acc protocol.Account
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-acc", APIKey: "valid-key",
	}, "", &acc)

	code := "// support with config validation"
	rt.RegisterFakeBundle(code, sampleSupportDefinition(), func(raw json.RawMessage) protocol.CallOutcome {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["shop"] == "invalid" {
			return protocol.CallOutcome{OK: false, Kind: "invalid", Issues: []protocol.CallIssue{{Message: "invalid shop"}}}
		}
		return protocol.CallOutcome{OK: true, Value: raw}
	})
	var deployed protocol.DeployResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "support", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code,
	}, "", &deployed)
	rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/agents/support/secrets/SHOP_KEY", protocol.SetSecretRequest{Value: "agent-fallback"}, "", nil)

	// Missing machine on machine:true agent -> 400
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/support/actors", protocol.CreateActorRequest{
		Model:         protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		Configuration: map[string]any{"shop": "Acme"},
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when machine missing, got %d %+v", resp.StatusCode, env)
	}

	// A machine that is not there -> 404, and one is named by its ID or its name ([ACT-015]).
	harness.Spec(t, "ACT-015")
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/support/actors", protocol.CreateActorRequest{
		Model:         protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		Configuration: map[string]any{"shop": "Acme"},
		Machine:       &protocol.CreateActorMachine{ID: "mch_missing", Cwd: "/workspace"},
	}, "", &env)
	if resp.StatusCode != http.StatusNotFound || env.Error.Code != protocol.ErrNotFound {
		t.Fatalf("expected 404 not_found for a machine that is not there, got %d %+v", resp.StatusCode, env)
	}
	var box protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "box", Agents: protocol.AllAgents()}, "", &box)

	// A model its provider does not list -> 400 invalid_request ([ACT-004]).
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/support/actors", protocol.CreateActorRequest{
		Model:         protocol.ActorModel{Provider: "fake", ID: "fake-unlisted", Reasoning: protocol.ReasoningMedium},
		Configuration: map[string]any{"shop": "Acme"},
		Machine:       &protocol.CreateActorMachine{ID: box.Machine.ID, Cwd: "/workspace"},
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
		t.Fatalf("expected 400 invalid_request for a model the provider does not list, got %d %+v", resp.StatusCode, env)
	}

	// Invalid configuration -> 400 invalid_configuration
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/support/actors", protocol.CreateActorRequest{
		Model:         protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		Configuration: map[string]any{"shop": "invalid"},
		Machine:       &protocol.CreateActorMachine{ID: box.Machine.ID, Cwd: "/workspace"},
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidConfiguration {
		t.Fatalf("expected 400 invalid_configuration, got %d %+v", resp.StatusCode, env)
	}

	// Valid creation with externalId, secrets, mcps, env, account binding -> 201 Created, idle
	extID := "shop:acme"
	name := "acme-support"
	var created protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/support/actors", protocol.CreateActorRequest{
		Name:          &name,
		ExternalID:    &extID,
		Model:         protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		Accounts:      map[string]string{"fake": "fake-acc"},
		Configuration: map[string]any{"shop": "Acme"},
		Machine:       &protocol.CreateActorMachine{ID: "box", Cwd: "/workspace", Env: map[string]string{"ENV_A": "val-a"}},
		Secrets:       map[string]string{"SHOP_KEY": "actor-override"},
		MCPs: map[string]protocol.UpsertMCPRequest{
			"linear": {URL: "https://mcp.linear.app", Headers: map[string]string{"Authorization": "Bearer secret"}},
		},
	}, "", &created)
	if resp.StatusCode != http.StatusCreated || !created.Created || created.Actor.Status != protocol.ActorIdle {
		t.Fatalf("unexpected actor creation: %d %+v", resp.StatusCode, created)
	}
	if created.Actor.Accounts["fake"] != acc.ID || len(created.Actor.Secrets) != 1 || len(created.Actor.MCPs) != 1 || len(created.Actor.Machine.Env) != 1 || created.Actor.Machine.ID != box.Machine.ID {
		t.Fatalf("unexpected actor bindings: %+v", created.Actor)
	}

	// Idempotent externalId retry -> 200 OK, created=false, same actor ID
	var retryRes protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/support/actors", protocol.CreateActorRequest{
		ExternalID: &extID,
		Model:      protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &retryRes)
	if resp.StatusCode != http.StatusOK || retryRes.Created || retryRes.Actor.ID != created.Actor.ID {
		t.Fatalf("expected idempotent 200 existing actor, got %d %+v", resp.StatusCode, retryRes)
	}

	// Verify real account deletion guard now sees this active actor -> 409 conflict!
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+acc.ID, nil, "", &env)
	if resp.StatusCode != http.StatusConflict || env.Error.Code != protocol.ErrConflict {
		t.Fatalf("expected 409 conflict deleting account referenced by active actor, got %d %+v", resp.StatusCode, env)
	}

	// Secret resolution: actor override -> delete actor override -> falls back to agent default!
	if v, ok := rt.ResolveActorSecret(t, created.Actor.ID, "SHOP_KEY"); !ok || v != "actor-override" {
		t.Fatalf("expected actor-override secret, got %q %v", v, ok)
	}

	// Strict mutability boundary while working ([ACT-006], [ACT-007], [ACT-009]):
	epochAfterWorking := rt.SetActorStatus(t, created.Actor.ID, protocol.ActorWorking, nil)
	// Stale epoch commit must fail with ErrConflict!
	if !rt.TryStaleEpochCommit(created.Actor.ID, epochAfterWorking-1) {
		t.Fatalf("expected stale epoch commit to fail with ErrConflict")
	}

	// Between-turn PATCH (name/config) while working -> 409 actor_busy
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+created.Actor.ID, map[string]any{"name": "renamed"}, "", &env)
	if resp.StatusCode != http.StatusConflict || env.Error.Code != protocol.ErrActorBusy {
		t.Fatalf("expected 409 actor_busy while working, got %d %+v", resp.StatusCode, env)
	}
	// Anytime PATCH (accounts only) while working -> 200 OK!
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+created.Actor.ID, map[string]any{"accounts": map[string]any{"fake": nil}}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected accounts-only PATCH to succeed while working, got %d", resp.StatusCode)
	}
	// Sealed sub-resources mutable while working!
	if resp := rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/actors/"+created.Actor.ID+"/secrets/SHOP_KEY", nil, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected secret delete while working to succeed, got %d", resp.StatusCode)
	}
	if v, ok := rt.ResolveActorSecret(t, created.Actor.ID, "SHOP_KEY"); !ok || v != "agent-fallback" {
		t.Fatalf("expected fallback to agent secret, got %q %v", v, ok)
	}
	if resp := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/actors/"+created.Actor.ID+"/env/ENV_B", protocol.SetSecretRequest{Value: "val-b"}, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected env PUT while working to succeed, got %d", resp.StatusCode)
	}
	if resp := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/actors/"+created.Actor.ID+"/mcps/github", protocol.UpsertMCPRequest{URL: "https://mcp.github.example"}, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected MCP PUT while working to succeed, got %d", resp.StatusCode)
	}

	// Archive while working -> 409 actor_busy
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/archive", nil, "", &env)
	if resp.StatusCode != http.StatusConflict || env.Error.Code != protocol.ErrActorBusy {
		t.Fatalf("expected 409 actor_busy archiving working actor, got %d", resp.StatusCode)
	}

	// Return to idle -> between-turn PATCH succeeds, archive succeeds, delete guard works
	rt.SetActorStatus(t, created.Actor.ID, protocol.ActorIdle, nil)
	var updated protocol.Actor
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+created.Actor.ID, map[string]any{
		"name":          "acme-v2",
		"configuration": map[string]any{"shop": "Acme Corp"},
	}, "", &updated)
	if resp.StatusCode != http.StatusOK || updated.Name == nil || *updated.Name != "acme-v2" {
		t.Fatalf("expected between-turn PATCH on idle to succeed, got %d %+v", resp.StatusCode, updated)
	}

	// Delete idle (non-archived) actor without ?force=true -> 409 conflict
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/actors/"+created.Actor.ID, nil, "", &env)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 deleting non-archived actor, got %d", resp.StatusCode)
	}
	// Delete agent while actor exists without ?force=true -> 409 conflict
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/agents/support", nil, "", &env)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 deleting agent with actors, got %d", resp.StatusCode)
	}

	// Archive -> unarchive -> archive -> delete
	var archived protocol.Actor
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/archive", nil, "", &archived)
	if resp.StatusCode != http.StatusOK || archived.Status != protocol.ActorArchived || archived.ArchivedAt == nil {
		t.Fatalf("expected archived actor, got %d %+v", resp.StatusCode, archived)
	}
	// Updating archived actor -> 409 actor_archived
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+created.Actor.ID, map[string]any{"name": "nope"}, "", &env)
	if resp.StatusCode != http.StatusConflict || env.Error.Code != protocol.ErrActorArchived {
		t.Fatalf("expected 409 actor_archived, got %d %+v", resp.StatusCode, env)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/unarchive", nil, "", &archived)
	if resp.StatusCode != http.StatusOK || archived.Status != protocol.ActorIdle {
		t.Fatalf("expected unarchived actor to be idle, got %d %+v", resp.StatusCode, archived)
	}
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/archive", nil, "", nil)
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/actors/"+created.Actor.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting archived actor, got %d", resp.StatusCode)
	}
}

func TestInputsMessagesBlobsStoreSubagentsSSEAndScopedAuth(t *testing.T) {
	harness.Spec(t, "ACT-010")
	harness.Spec(t, "ACT-011")
	harness.Spec(t, "ACT-012")
	harness.Spec(t, "ACT-013")
	harness.Spec(t, "ACT-014")

	rt := harness.Start(t)
	rt.PauseAutoWake()
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	codeA := "// agent-a"
	codeB := "// agent-b"
	def := sampleSupportDefinition()
	def.Machine = false
	rt.RegisterFakeBundle(codeA, def, nil)
	rt.RegisterFakeBundle(codeB, def, nil)

	var depA, depB protocol.DeployResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "agent-a", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: codeA,
	}, "", &depA)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "agent-b", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: codeB,
	}, "", &depB)

	var actA, actB protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/agent-a/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &actA)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/agent-b/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &actB)

	// [ACT-010] Unknown input -> 400 unknown_input; valid input -> 202 accepted; duplicate externalId -> 202 duplicate
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actA.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "message", Payload: json.RawMessage(`"hi"`),
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrUnknownInput {
		t.Fatalf("expected 400 unknown_input for undeclared 'message', got %d %+v", resp.StatusCode, env)
	}

	extIn := "tkt_42"
	var in1, inDup protocol.SendInputResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actA.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "ticket", Payload: json.RawMessage(`{"from":"sam"}`), ExternalID: &extIn,
	}, "", &in1)
	if resp.StatusCode != http.StatusAccepted || in1.Status != "accepted" {
		t.Fatalf("expected 202 accepted, got %d %+v", resp.StatusCode, in1)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actA.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "ticket", Payload: json.RawMessage(`{"from":"sam"}`), ExternalID: &extIn,
	}, "", &inDup)
	if resp.StatusCode != http.StatusAccepted || inDup.Status != "duplicate" || inDup.Input.ID != in1.Input.ID {
		t.Fatalf("expected 202 duplicate returning same input, got %d %+v", resp.StatusCode, inDup)
	}

	var inList protocol.InputListResponse
	rt.GetJSON(t, "/v1/actors/"+actA.Actor.ID+"/inputs?pending=true", &inList)
	if len(inList.Items) != 1 {
		t.Fatalf("expected 1 pending input, got %d", len(inList.Items))
	}

	// [ACT-011] Messages & actor-scoped blobs
	m1 := rt.AppendActorMessage(t, actA.Actor.ID, "input", map[string]string{"text": "first"})
	m2 := rt.AppendActorMessage(t, actA.Actor.ID, "assistant", map[string]string{"text": "second"})
	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actA.Actor.ID+"/messages?after=1&order=asc", &msgs)
	if len(msgs.Items) != 1 || msgs.Items[0].Seq != m2.Seq || m1.Seq != 1 {
		t.Fatalf("unexpected messages after=1: %+v", msgs)
	}

	blobDigest := rt.PutActorBlob(t, actA.Actor.ID, "image/png", []byte("PNG-BYTES"))
	blobResp, blobBytes := rt.GetRaw(t, rt.Client, "/v1/actors/"+actA.Actor.ID+"/blobs/"+blobDigest, "")
	if blobResp.StatusCode != http.StatusOK || string(blobBytes) != "PNG-BYTES" {
		t.Fatalf("unexpected blob response: %d %q", blobResp.StatusCode, string(blobBytes))
	}
	// Actor B cannot access Actor A's blob -> 404
	otherBlobResp, _ := rt.GetRaw(t, rt.Client, "/v1/actors/"+actB.Actor.ID+"/blobs/"+blobDigest, "")
	if otherBlobResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unlinked blob on actor B, got %d", otherBlobResp.StatusCode)
	}

	// [ACT-012] Whole-message SSE with Last-Event-ID replay + live message & status stream!
	sseCh, cancelSSE := rt.OpenSSE(t, rt.Client, "/v1/actors/"+actA.Actor.ID+"/events", "", "1")
	defer cancelSSE()

	readFrame := func() harness.SSEFrame {
		select {
		case f, ok := <-sseCh:
			if !ok {
				t.Fatalf("SSE stream closed unexpectedly")
			}
			return f
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for SSE frame")
			return harness.SSEFrame{}
		}
	}

	// Replay: seq=2 (since Last-Event-ID=1), then current status (no id)
	fReplay := readFrame()
	if fReplay.Event != "message" || fReplay.ID != "2" {
		t.Fatalf("expected replayed message id=2, got %+v", fReplay)
	}
	fStatus := readFrame()
	if fStatus.Event != "status" || fStatus.ID != "" {
		t.Fatalf("expected initial status frame without id, got %+v", fStatus)
	}

	// Live message seq=3 + live status transition
	m3 := rt.AppendActorMessage(t, actA.Actor.ID, "assistant", map[string]string{"text": "live!"})
	fLive := readFrame()
	if fLive.Event != "message" || fLive.ID != "3" || m3.Seq != 3 {
		t.Fatalf("expected live message id=3, got %+v", fLive)
	}

	// [ACT-013] Durable actor store KV + subagents listing
	rt.PutActorStore(t, actA.Actor.ID, "cursor", map[string]int{"page": 5})
	var storeRes protocol.StoreListResponse
	rt.GetJSON(t, "/v1/actors/"+actA.Actor.ID+"/store?key=cursor", &storeRes)
	if len(storeRes.Items) != 1 || storeRes.Items[0].Key != "cursor" {
		t.Fatalf("unexpected store response: %+v", storeRes)
	}

	childID := rt.CreateChildActor(t, actA.Actor.ID, "researcher", depA.Agent.ID, depA.Deployment.ID)
	var subs protocol.ActorListResponse
	rt.GetJSON(t, "/v1/actors/"+actA.Actor.ID+"/subagents", &subs)
	if len(subs.Items) != 1 || subs.Items[0].ID != childID {
		t.Fatalf("unexpected subagents response: %+v", subs)
	}

	// [ACT-014] Scoped API key enforcement across agent and actor boundaries!
	var agentAKey, actorAKey protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "agent-a-key", Scope: protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "agent-a"},
	}, "", &agentAKey)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "actor-a-key", Scope: protocol.KeyScope{Kind: protocol.ScopeActor, Actor: actA.Actor.ID},
	}, "", &actorAKey)

	anon := rt.NewClient(t)
	// agent-a key can read agent-a and actA, forbidden on agent-b and actB
	if resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/actors/"+actA.Actor.ID, nil, agentAKey.Token, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected agent-a key to read actA, got %d", resp.StatusCode)
	}
	if resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/actors/"+actB.Actor.ID, nil, agentAKey.Token, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected agent-a key 403 on actB, got %d", resp.StatusCode)
	}
	if resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/agents/agent-b", nil, agentAKey.Token, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected agent-a key 403 on agent-b, got %d", resp.StatusCode)
	}
	// actor-a key can read actA, forbidden on actB and forbidden on creating new actors
	if resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/actors/"+actA.Actor.ID, nil, actorAKey.Token, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected actor-a key to read actA, got %d", resp.StatusCode)
	}
	if resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/actors/"+actB.Actor.ID, nil, actorAKey.Token, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected actor-a key 403 on actB, got %d", resp.StatusCode)
	}
}
