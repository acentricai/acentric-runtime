package conformance_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// [ACT-010] An input's handler runs as the input is sent, once: what it refuses, or fails on, is
// not taken (400 invalid_input), an input sent again runs nothing, and the actor reads what the
// handler made of it.
func TestAnInputIsHandledAsItIsSent(t *testing.T) {
	rt := setupHarnessRuntime(t)

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "desk"},
		Inputs:       []protocol.AgentInputDef{{Type: "ticket", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// desk", def, nil, nil, nil)
	var handled atomic.Int32
	rt.SetInputHandler("// desk", func(typ string, payload json.RawMessage) protocol.CallOutcome {
		handled.Add(1)
		var ticket struct {
			Title string `json:"title"`
			Boom  bool   `json:"boom"`
		}
		_ = json.Unmarshal(payload, &ticket)
		switch {
		case ticket.Boom:
			return protocol.CallOutcome{Kind: "error", Error: &protocol.CallError{Name: "Error", Message: "the ticket system is down"}}
		case ticket.Title == "":
			return protocol.CallOutcome{Kind: "invalid", Issues: []protocol.CallIssue{{Message: "Required", Path: []any{"title"}}}}
		}
		b, _ := json.Marshal("Ticket: " + ticket.Title)
		return protocol.CallOutcome{OK: true, Value: b}
	})
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "desk", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// desk",
	}, "", nil)
	var desk protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/desk/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &desk)
	send := func(payload string, externalID *string, out any) *http.Response {
		return rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+desk.Actor.ID+"/inputs", protocol.SendInputRequest{
			Type: "ticket", Payload: json.RawMessage(payload), ExternalID: externalID,
		}, "", out)
	}

	var env protocol.ErrorEnvelope
	if resp := send(`{}`, nil, &env); resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidInput ||
		!strings.Contains(env.Error.Message, "title: Required") {
		t.Fatalf("a payload the handler refuses: %d %+v", resp.StatusCode, env)
	}
	env = protocol.ErrorEnvelope{}
	if resp := send(`{"title":"x","boom":true}`, nil, &env); resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidInput ||
		!strings.Contains(env.Error.Message, "the ticket system is down") {
		t.Fatalf("a payload the handler fails on: %d %+v", resp.StatusCode, env)
	}
	var inputs protocol.InputListResponse
	rt.GetJSON(t, "/v1/actors/"+desk.Actor.ID+"/inputs", &inputs)
	if len(inputs.Items) != 0 {
		t.Fatalf("refused inputs were kept: %+v", inputs.Items)
	}

	rt.ResetFakeRequests("fake")
	rt.EnqueueFakeReply("fake", "On it.")
	ext := "tkt-7"
	var first, again protocol.SendInputResponse
	if resp := send(`{"title":"Printer on fire"}`, &ext, &first); resp.StatusCode != http.StatusAccepted || first.Status != "accepted" {
		t.Fatalf("a payload the handler takes: %d %+v", resp.StatusCode, first)
	}
	rt.WaitActorIdle(t, desk.Actor.ID)
	if resp := send(`{"title":"Printer on fire"}`, &ext, &again); resp.StatusCode != http.StatusAccepted || again.Status != "duplicate" || again.Input.ID != first.Input.ID {
		t.Fatalf("the input sent again: %d %+v", resp.StatusCode, again)
	}
	// Two refused, one taken; not again for the duplicate, nor for the turn that read it.
	if n := handled.Load(); n != 3 {
		t.Fatalf("the handler ran %d times, not 3", n)
	}
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) == 0 {
		t.Fatal("the model was not called")
	}
	var read string
	for _, m := range reqs[0].Messages {
		read += m.Text
		for _, p := range m.Parts {
			read += p.Text
		}
	}
	if !strings.Contains(read, `<input type="ticket"`) || !strings.Contains(read, "Ticket: Printer on fire") {
		t.Fatalf("the actor did not read what the handler made: %s", read)
	}
}
