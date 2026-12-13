package conformance_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const persistentAnswer = `{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done"}]}]}`

func persistentActor(t *testing.T, api *standIn) (*harness.Runtime, string) {
	t.Helper()
	rt := setupHarnessRuntime(t)
	url := api.server.URL
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{Provider: "openai", Name: "persistent", APIKey: "k", BaseURL: &url}, "", nil)
	const code = "// persistent"
	def := protocol.AgentDefinition{Providers: []protocol.AgentProviderDef{{ID: "openai"}, {ID: "chatgpt"}}, Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "work"}, Inputs: []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}}}
	rt.RegisterScriptedBundle(code, def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{Agent: "persistent", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code}, "", nil)
	var created protocol.CreateActorResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/persistent/actors", protocol.CreateActorRequest{Model: protocol.ActorModel{Provider: "openai", ID: "gpt-6.3-astra", ReasoningMode: "persistent"}}, "", &created)
	if resp.StatusCode != 201 {
		t.Fatalf("create persistent actor: %d", resp.StatusCode)
	}
	return rt, created.Actor.ID
}

func TestPersistentReplay(t *testing.T) {
	harness.Spec(t, "HAR-035")
	harness.Spec(t, "ACT-004")
	harness.Spec(t, "ACT-006")
	api := newStandIn(t)
	var calls atomic.Int32
	api.answers(func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		n := calls.Add(1)
		raw, _ := json.Marshal(b)
		body := string(raw)
		if n <= 2 {
			if b["store"] != false || !strings.Contains(body, `"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}`) || !strings.Contains(body, "reasoning.encrypted_content") || strings.Count(body, `"type":"clock"`) != 1 || strings.Contains(body, `"effort"`) {
				t.Errorf("persistent payload: %s", body)
			}
		} else if strings.Contains(body, "clock") || strings.Contains(body, "reasoning_deadline") || !strings.Contains(body, `"effort":"high"`) {
			t.Errorf("fixed payload: %s", body)
		}
		if n == 1 {
			writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[
 {"type":"reasoning_deadline","id":"rd","reason":"activated","deadline":"2026-12-08T11:00:00Z"},
 {"type":"current_time_reminder","current_time":"2026-12-07T12:00:00Z"},
 {"type":"clock_call","call_id":"c"},{"type":"clock_call_output","call_id":"c","output":"2026-12-07T12:00:00Z"},
 {"type":"reasoning","encrypted_content":"secret"},
 {"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"working"}]},
 {"type":"function_call","name":"unknown","call_id":"f","arguments":"{}"}]}`)
			return
		}
		if n == 2 {
			rest := body
			for _, s := range []string{"reasoning_deadline", "current_time_reminder", `"clock_call"`, "clock_call_output", `"encrypted_content":"secret"`, `"phase":"commentary"`, `"function_call"`, `"function_call_output"`} {
				_, after, ok := strings.Cut(rest, s)
				if !ok {
					t.Errorf("missing %s in %s", s, body)
					break
				}
				rest = after
			}
			if strings.Count(body, "function_call_output") != 1 {
				t.Error("hosted clock treated as local tool")
			}
		}
		writeStatus(w, 200, nil, persistentAnswer)
	})
	rt, id := persistentActor(t, api)
	for _, model := range []map[string]string{{"reasoningMode": "persistent", "reasoning": "low"}, {"reasoningMode": "bad"}, {"provider": "chatgpt", "id": "gpt-6.3-astra"}, {"id": "gpt-6.2-sol"}} {
		if resp := rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+id, map[string]any{"model": model}, "", nil); resp.StatusCode != 400 {
			t.Fatalf("accepted %v: %d", model, resp.StatusCode)
		}
	}
	sendTurn(t, rt, id, "start")
	if calls.Load() != 2 || rt.ActorTurn(t, id).DeadlineMs != rt.Now().Add(23*time.Hour).UnixMilli() {
		t.Fatal("lost deadline across tool continuation")
	}
	// Simulate a restart between receiving tool results and the next call.
	rt.SeedModelCutOff(t, id, 0)
	rt.Advance(23 * time.Hour)
	rt.RecoverActor(t, id)
	rt.WaitActorIdle(t, id)
	assertDeadlineFailure(t, rt, id)
	if calls.Load() != 2 {
		t.Fatal("renewed expired turn after restart")
	}
	setLevel(t, rt, id, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningHigh)})
	sendTurn(t, rt, id, "fixed")
}

func assertDeadlineFailure(t *testing.T, rt *harness.Runtime, id string) {
	t.Helper()
	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+id, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "failed" || actor.LastTurn.Reason != "reasoning_deadline_exceeded" {
		t.Fatalf("end: %+v", actor.LastTurn)
	}
}

func TestPersistentExpiry(t *testing.T) {
	harness.Spec(t, "HAR-003")
	harness.Spec(t, "HAR-031")
	harness.Spec(t, "HAR-035")
	api := newStandIn(t)
	var calls atomic.Int32
	api.answers(func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		switch calls.Add(1) {
		case 1:
			writeStatus(w, 200, nil, `{"object":"response","status":"incomplete","incomplete_details":{"reason":"reasoning_deadline_exceeded"},"output":[{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"unfinished"}]}],"usage":{"input_tokens":42,"output_tokens":20}}`)
		case 2:
			writeStatus(w, 400, nil, `{"error":{"code":"reasoning_deadline_exceeded","message":"deadline passed"}}`)
		default:
			raw, _ := json.Marshal(b)
			if strings.Contains(string(raw), "unfinished") {
				t.Error("replayed expired turn")
			}
			writeStatus(w, 200, nil, persistentAnswer)
		}
	})
	rt, id := persistentActor(t, api)
	for i := 1; i <= 2; i++ {
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/inputs", protocol.SendInputRequest{Type: "msg", Payload: json.RawMessage(`{"text":"expire"}`)}, "", nil)
		rt.WaitActorIdle(t, id)
		assertDeadlineFailure(t, rt, id)
		if int(calls.Load()) != i {
			t.Fatal("retried expiry")
		}
	}
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/retry", nil, "", nil); resp.StatusCode != 409 {
		t.Fatalf("expired retry status: %d", resp.StatusCode)
	}
	var usage protocol.UsageReport
	rt.GetJSON(t, "/v1/usage?root="+id, &usage)
	if usage.Totals.TotalInput != 42 || usage.Totals.Output != 20 {
		t.Fatalf("lost incomplete usage: %+v", usage.Totals)
	}
	sendTurn(t, rt, id, "fresh")
}

func TestPersistentCompaction(t *testing.T) {
	harness.Spec(t, "HAR-027")
	harness.Spec(t, "HAR-035")
	api := newStandIn(t)
	var calls atomic.Int32
	api.answers(func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		raw, _ := json.Marshal(b)
		body := string(raw)
		if !strings.Contains(body, `"type":"clock"`) || !strings.Contains(body, `"deadline":"24h"`) || strings.Contains(body, "configuration_update") {
			t.Errorf("lost persistent settings: %s", body)
		}
		switch calls.Add(1) {
		case 1:
			writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[{"type":"reasoning_deadline","deadline":"2026-12-08T10:00:00Z","reason":"activated"},{"type":"message","phase":"commentary","role":"assistant","content":[{"type":"output_text","text":"ongoing"}]}],"usage":{"input_tokens":900000,"output_tokens":1}}`)
		case 2:
			if !strings.Contains(body, "compaction_trigger") || !strings.Contains(body, "2026-12-08T10:00:00Z") {
				t.Errorf("compaction lost deadline: %s", body)
			}
			writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[{"type":"compaction","encrypted_content":"sealed"},{"type":"reasoning_deadline","id":"repeated","deadline":"2026-12-08T10:00:00Z","reason":"activated"}]}`)
		default:
			if !strings.Contains(body, "sealed") || !strings.Contains(body, "repeated") {
				t.Errorf("lost compaction state: %s", body)
			}
			writeStatus(w, 200, nil, persistentAnswer)
		}
	})
	rt, id := persistentActor(t, api)
	sendTurn(t, rt, id, "compact")
	if calls.Load() != 3 || rt.ActorTurn(t, id).DeadlineMs != rt.Now().Add(22*time.Hour).UnixMilli() {
		t.Fatal("compaction changed the turn cutoff")
	}
}

func TestPersistentInterrupt(t *testing.T) {
	harness.Spec(t, "HAR-035")
	api := newStandIn(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		close(started)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-time.After(10 * time.Second):
			t.Error("persistent request still running")
		}
	})
	rt, id := persistentActor(t, api)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/inputs", protocol.SendInputRequest{Type: "msg", Payload: json.RawMessage(`{"text":"work"}`)}, "", nil)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no model request")
	}
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/interrupt", nil, "", nil)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("interrupt did not cancel HTTP request")
	}
	rt.WaitActorIdle(t, id)
	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+id, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "interrupted" {
		t.Fatalf("interrupt: %+v", actor.LastTurn)
	}
}

func TestPersistentModeChanges(t *testing.T) {
	harness.Spec(t, "HAR-033")
	harness.Spec(t, "HAR-023")
	harness.Spec(t, "HAR-035")
	api := newStandIn(t)
	var calls atomic.Int32
	api.answers(func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		n := calls.Add(1)
		raw, _ := json.Marshal(b)
		body := string(raw)
		if n == 1 || n == 3 {
			if strings.Contains(body, "effort") || strings.Contains(body, "configuration_update") || !strings.Contains(body, `"type":"clock"`) {
				t.Errorf("fixed update leaked into persistent call %d", n)
			}
			writeStatus(w, 200, nil, strings.Replace(persistentAnswer, `"output":[`, `"output":[{"type":"reasoning_deadline","reason":"activated","deadline":"2026-12-08T12:00:00Z"},{"type":"reasoning","encrypted_content":"secret"},`, 1))
			return
		}
		if strings.Contains(body, "reasoning_deadline") || strings.Contains(body, "secret") || strings.Contains(body, `"type":"clock"`) || !strings.Contains(body, `"effort":"high"`) {
			t.Error("persistent state leaked into fixed call")
		}
		writeStatus(w, 200, nil, persistentAnswer)
	})
	rt, id := persistentActor(t, api)
	sendTurn(t, rt, id, "persistent")
	setLevel(t, rt, id, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningHigh)})
	sendTurn(t, rt, id, "fixed")
	setLevel(t, rt, id, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningLow)})
	mode := protocol.ReasoningPersistent
	setLevel(t, rt, id, protocol.UpdateActorModel{ReasoningMode: &mode})
	sendTurn(t, rt, id, "persistent again")
}
