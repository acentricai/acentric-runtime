package conformance_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// machineAgentDef is an agent whose actors work on a machine.
func machineAgentDef(subagents ...protocol.AgentSubagentDef) protocol.AgentDefinition {
	return protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Machine:      true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "works on a machine"},
		Inputs:       []protocol.AgentInputDef{{Type: "task", Schema: map[string]any{"type": "object"}}},
		Subagents:    subagents,
	}
}

func deployMachineAgent(t *testing.T, rt *harness.Runtime, name string, subagents ...protocol.AgentSubagentDef) protocol.DeployResponse {
	t.Helper()
	code := "// " + name
	rt.RegisterScriptedBundle(code, machineAgentDef(subagents...), nil, func(string, json.RawMessage) protocol.CallOutcome {
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{"model":{"provider":"fake","id":"fake-default"}}`)}
	}, nil)
	var dep protocol.DeployResponse
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: name, Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code,
	}, "", &dep); resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("deploy %s: %d", name, resp.StatusCode)
	}
	return dep
}

func createActorOn(t *testing.T, rt *harness.Runtime, agent, machine string) (*http.Response, protocol.CreateActorResponse, protocol.ErrorEnvelope) {
	t.Helper()
	var raw json.RawMessage
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/"+agent+"/actors", protocol.CreateActorRequest{
		Model:   protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		Machine: &protocol.CreateActorMachine{ID: machine, Cwd: "/workspace"},
	}, "", &raw)
	var created protocol.CreateActorResponse
	var env protocol.ErrorEnvelope
	_ = json.Unmarshal(raw, &created)
	_ = json.Unmarshal(raw, &env)
	return resp, created, env
}

func TestMachinesSayWhichAgentsWorkOnThem(t *testing.T) {
	harness.Spec(t, "MACH-021")
	rt := setupHarnessRuntime(t)
	rt.PauseAutoWake()
	coder := deployMachineAgent(t, rt, "coder")
	deployMachineAgent(t, rt, "writer")

	// A machine is for no agent until it is said which.
	var box protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "box"}, "", &box)
	if box.Machine.Agents.All || len(box.Machine.Agents.IDs) != 0 {
		t.Fatalf("expected a new machine to be for no agent, got %+v", box.Machine.Agents)
	}
	raw, _ := json.Marshal(box.Machine)
	if !strings.Contains(string(raw), `"agents":[]`) {
		t.Fatalf("expected agents [] in %s", raw)
	}
	resp, _, env := createActorOn(t, rt, "coder", "box")
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest || !strings.Contains(env.Error.Message, "is not for the agent") {
		t.Fatalf("expected 400 for an actor on a machine not for its agent, got %d %+v", resp.StatusCode, env)
	}

	// An agent that is not there is refused; agents are named by name or ID and kept by ID.
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/machines/box", protocol.UpdateMachineRequest{
		Agents: &protocol.MachineAgents{IDs: []string{"nobody"}},
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
		t.Fatalf("expected 400 for an agent that is not there, got %d %+v", resp.StatusCode, env)
	}
	var m protocol.Machine
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/machines/box", protocol.UpdateMachineRequest{
		Agents: &protocol.MachineAgents{IDs: []string{"coder", coder.Agent.ID}},
	}, "", &m)
	if resp.StatusCode != http.StatusOK || m.Agents.All || !slices.Equal(m.Agents.IDs, []string{coder.Agent.ID}) {
		t.Fatalf("expected the machine to be for coder, got %d %+v", resp.StatusCode, m.Agents)
	}
	resp, onBox, _ := createActorOn(t, rt, "coder", "box")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected coder's actor on box, got %d", resp.StatusCode)
	}
	if resp, _, env = createActorOn(t, rt, "writer", "box"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected writer's actor refused on box, got %d %+v", resp.StatusCode, env)
	}

	// Actors already on it stay when it is for others from now on.
	rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/machines/box", protocol.UpdateMachineRequest{
		Agents: &protocol.MachineAgents{IDs: []string{"writer"}},
	}, "", &m)
	var kept protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+onBox.Actor.ID, &kept)
	if kept.Machine == nil || kept.Machine.ID != box.Machine.ID {
		t.Fatalf("expected coder's actor to stay on box, got %+v", kept.Machine)
	}

	// "*" is every agent, the ones deployed later too.
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/machines/box", map[string]any{"agents": "*"}, "", &m)
	if resp.StatusCode != http.StatusOK || !m.Agents.All {
		t.Fatalf("expected the machine to be for every agent, got %d %+v", resp.StatusCode, m.Agents)
	}
	deployMachineAgent(t, rt, "later")
	if resp, _, env = createActorOn(t, rt, "later", "box"); resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected an agent deployed later on a machine for every agent, got %d %+v", resp.StatusCode, env)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", map[string]any{"name": "odd", "agents": 7}, "", &env)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for agents that are neither \"*\" nor a list, got %d", resp.StatusCode)
	}
}

func TestSubagentsOnlyWorkOnMachinesForTheirAgent(t *testing.T) {
	harness.Spec(t, "MACH-021")
	rt := setupHarnessRuntime(t)
	deployMachineAgent(t, rt, "worker")
	deployMachineAgent(t, rt, "lead", protocol.AgentSubagentDef{Alias: "worker", Agent: "worker", Description: "Worker", Creates: true})

	var box protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{
		Name: "box", Agents: &protocol.MachineAgents{IDs: []string{"lead"}},
	}, "", &box)
	resp, lead, _ := createActorOn(t, rt, "lead", "box")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create lead: %d", resp.StatusCode)
	}

	spawn := func(name string) {
		rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "tc_" + name, Name: "spawn_agent", Arguments: json.RawMessage(`{"agent":"worker","name":"` + name + `"}`)})
		rt.EnqueueFakeReply("fake", "Spawned.")
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+lead.Actor.ID+"/inputs", protocol.SendInputRequest{
			Type: "task", Payload: json.RawMessage(`{}`),
		}, "", nil)
		rt.WaitActorIdle(t, lead.Actor.ID)
	}
	subagents := func() []protocol.Actor {
		var subs protocol.ActorListResponse
		rt.GetJSON(t, "/v1/actors/"+lead.Actor.ID+"/subagents", &subs)
		return subs.Items
	}

	// Working where its parent does is refused when that machine is not for its agent.
	spawn("w1")
	if subs := subagents(); len(subs) != 0 {
		t.Fatalf("expected no subagent on a machine not for its agent, got %+v", subs)
	}
	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+lead.Actor.ID+"/messages?order=asc", &msgs)
	if !strings.Contains(mustMarshal(msgs.Items), "is not for the agent") {
		t.Fatalf("expected the spawn to say the machine is not for the agent, got %s", mustMarshal(msgs.Items))
	}

	rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/machines/box", protocol.UpdateMachineRequest{
		Agents: &protocol.MachineAgents{IDs: []string{"lead", "worker"}},
	}, "", nil)
	spawn("w2")
	deadline := time.Now().Add(5 * time.Second)
	subs := subagents()
	for len(subs) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		subs = subagents()
	}
	if len(subs) != 1 || subs[0].Machine == nil || subs[0].Machine.ID != box.Machine.ID {
		t.Fatalf("expected w2 on lead's machine, got %+v", subs)
	}
}

func TestListMachinesByAgentAndActor(t *testing.T) {
	harness.Spec(t, "MACH-002")
	rt := setupHarnessRuntime(t)
	rt.PauseAutoWake()
	deployMachineAgent(t, rt, "coder")
	writer := deployMachineAgent(t, rt, "writer")
	for _, name := range []string{"m1", "m2", "m3"} {
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: name, Agents: protocol.AllAgents()}, "", nil)
	}
	_, c1, _ := createActorOn(t, rt, "coder", "m1")
	_, w2, _ := createActorOn(t, rt, "writer", "m2")
	_, w3, _ := createActorOn(t, rt, "writer", "m3")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+w3.Actor.ID+"/archive", nil, "", nil)

	names := func(query string) []string {
		var list protocol.MachineListResponse
		if resp := rt.GetJSON(t, "/v1/machines?"+query, &list); resp.StatusCode != http.StatusOK {
			t.Fatalf("list %s: %d", query, resp.StatusCode)
		}
		var out []string
		for _, m := range list.Items {
			out = append(out, m.Name)
		}
		slices.Sort(out)
		return out
	}
	// An agent's machines are the ones its actors that are not archived use; an agent is named
	// by its name or its ID.
	if got := names("agent=writer"); !slices.Equal(got, []string{"m2"}) {
		t.Fatalf("agent=writer: %v", got)
	}
	if got := names("agent=coder," + writer.Agent.ID); !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("agent=coder,writer: %v", got)
	}
	// An actor's machine is listed, archived or not; agents and actors add up.
	if got := names("actor=" + w3.Actor.ID); !slices.Equal(got, []string{"m3"}) {
		t.Fatalf("actor=w3: %v", got)
	}
	if got := names("agent=coder&actor=" + w2.Actor.ID + "," + w3.Actor.ID); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
		t.Fatalf("agent=coder&actor=w2,w3: %v", got)
	}
	if got := names("actor=" + c1.Actor.ID + "&name=m2"); len(got) != 0 {
		t.Fatalf("actor=c1&name=m2: %v", got)
	}
	var env protocol.ErrorEnvelope
	if resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines?agent=nobody", nil, "", &env); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for an agent that is not there, got %d", resp.StatusCode)
	}
}

func TestSandboxCreateDefaultsAndAccountSandboxes(t *testing.T) {
	harness.Spec(t, "MACH-011")
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")
	rt.EnableAutoSandboxDaemons(t)
	rt.HandOutLinuxProgram()
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "fake-cloud", Name: "cloud", APIKey: "sb-valid-key",
	}, "", nil)
	rt.WaitSandboxTemplate(t, "cloud", "base")

	var env protocol.ErrorEnvelope
	for _, bad := range []map[string]any{
		{"account": "cloud", "idleTimeoutSeconds": 59},
		{"account": "cloud", "idleTimeoutSeconds": 2_592_001},
		{"account": "cloud", "wait": -1},
		{"account": "cloud", "wait": 121},
	} {
		if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", bad, "", &env); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d", bad, resp.StatusCode)
		}
	}

	// Left out: a `sandbox-` name, an hour's idle, for no agent, and it waits for the daemon. The
	// daemon reaches the server where the request came to.
	var sb protocol.Machine
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "cloud"}, "", &sb)
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(sb.Name, "sandbox-") || len(sb.Name) != len("sandbox-")+8 {
		t.Fatalf("expected a sandbox- name, got %d %+v", resp.StatusCode, sb)
	}
	if sb.Sandbox == nil || sb.Sandbox.IdleTimeoutSeconds != protocol.SandboxIdleDefault || sb.Agents.All || len(sb.Agents.IDs) != 0 {
		t.Fatalf("expected an hour's idle and no agents, got %+v %+v", sb.Sandbox, sb.Agents)
	}
	if !sb.Online {
		t.Fatalf("expected create to wait for the daemon to connect, got %+v", sb)
	}

	var other protocol.Machine
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
		Account: "cloud", Name: "other", Agents: protocol.AllAgents(), Wait: seconds(0),
	}, "", &other)
	if !other.Agents.All {
		t.Fatalf("expected other to be for every agent, got %+v", other.Agents)
	}

	// An account's sandboxes, each as its provider has it now.
	states := func() map[string]protocol.SandboxState {
		var list protocol.MachineListResponse
		if resp := rt.GetJSON(t, "/v1/sandbox-accounts/cloud/sandboxes", &list); resp.StatusCode != http.StatusOK {
			t.Fatalf("account sandboxes: %d", resp.StatusCode)
		}
		out := map[string]protocol.SandboxState{}
		for _, m := range list.Items {
			out[m.Name] = m.Sandbox.State
		}
		return out
	}
	if got := states(); len(got) != 2 || got[sb.Name] != protocol.SandboxRunning || got["other"] != protocol.SandboxRunning {
		t.Fatalf("expected both running, got %v", got)
	}
	rt.LoseFakeSandbox(other.ID)
	if got := states(); got[sb.Name] != protocol.SandboxRunning || got["other"] != protocol.SandboxGone {
		t.Fatalf("expected other gone, got %v", got)
	}
	rt.FailFakeSandboxLists(true)
	if got := states(); got[sb.Name] != protocol.SandboxUnknown || got["other"] != protocol.SandboxUnknown {
		t.Fatalf("expected unknown while the provider can't be asked, got %v", got)
	}
	rt.FailFakeSandboxLists(false)
	if resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/sandbox-accounts/nowhere/sandboxes", nil, "", &env); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for an account that is not there, got %d", resp.StatusCode)
	}
}
