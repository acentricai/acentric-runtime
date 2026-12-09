package conformance_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// [HAR-007] [HAR-009] The engine's own tools are offered with the arguments they take, and
// `spawn_agent` names the subagents the actor can create, with what each is created with: a
// model cannot call what it is not told of.
func TestTheEngineOwnToolsAreOfferedWithTheirArguments(t *testing.T) {
	rt := setupHarnessRuntime(t)

	parentDef := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "lead"},
		Inputs:       []protocol.AgentInputDef{{Type: "task", Schema: map[string]any{"type": "object"}}},
		Subagents: []protocol.AgentSubagentDef{
			{Alias: "researcher", Agent: "researcher", Description: "Finds and reads sources", Creates: true,
				Schema: map[string]any{"type": "object", "properties": map[string]any{"topic": map[string]any{"type": "string"}}}},
			{Alias: "writer", Agent: "writer", Description: "Writes the report", Creates: true},
		},
	}
	rt.RegisterScriptedBundle("// lead", parentDef, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "lead", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// lead",
	}, "", nil)

	var lead protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/lead/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &lead)

	rt.ResetFakeRequests("fake")
	rt.EnqueueFakeReply("fake", "Nothing to do.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+lead.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "task", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt.WaitActorIdle(t, lead.Actor.ID)

	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) == 0 {
		t.Fatal("the model was not called")
	}
	offered := map[string]harness.RecordedTool{}
	for _, tool := range reqs[len(reqs)-1].Tools {
		offered[tool.Name] = tool
	}

	for name, wantArgs := range map[string][]string{
		"spawn_agent":   {"agent", "name", "params"},
		"message_agent": {"to", "message"},
		"schedule":      {"note", "in", "at", "cron"},
		"stop":          {"id"},
	} {
		tool, ok := offered[name]
		if !ok {
			t.Fatalf("%s was not offered: %v", name, reqs[len(reqs)-1].ToolNames)
		}
		props, _ := tool.Schema["properties"].(map[string]any)
		for _, arg := range wantArgs {
			if _, ok := props[arg]; !ok {
				t.Errorf("%s's schema has no %s: %v", name, arg, tool.Schema)
			}
		}
	}
	// A schedule can run bash only on a machine, and code only in code mode.
	if props, _ := offered["schedule"].Schema["properties"].(map[string]any); props["bash"] != nil || props["code"] != nil {
		t.Errorf("schedule offers bash or code to an actor with neither: %v", props)
	}

	spawn := offered["spawn_agent"]
	for _, want := range []string{"researcher: Finds and reads sources", `"topic"`, "writer: Writes the report"} {
		if !strings.Contains(spawn.Description, want) {
			t.Errorf("spawn_agent's description does not have %q:\n%s", want, spawn.Description)
		}
	}
	agentArg, _ := spawn.Schema["properties"].(map[string]any)["agent"].(map[string]any)
	if enum, _ := agentArg["enum"].([]any); len(enum) != 2 || enum[0] != "researcher" || enum[1] != "writer" {
		t.Errorf("spawn_agent's agent is not one of the subagents: %v", agentArg)
	}
	if !strings.Contains(offered["message_agent"].Description, "one of your subagents") ||
		strings.Contains(offered["message_agent"].Description, "parent") {
		t.Errorf("message_agent is not of this actor's subagents alone: %s", offered["message_agent"].Description)
	}
}
