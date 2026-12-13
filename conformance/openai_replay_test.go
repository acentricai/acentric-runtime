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

func TestOpenAIModelReasoningReplay(t *testing.T) {
	harness.Spec(t, "HAR-023")
	api := newStandIn(t)
	api.answers(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		writeStatus(w, 200, nil, persistentAnswer)
	})
	harness.Spec(t, "CGP-003")
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{ChatGPT: &harness.ChatGPTOptions{Issuer: api.server.URL, APIBaseURL: api.server.URL}})
	for _, provider := range []string{"openai", "chatgpt"} {
		t.Run(provider, func(t *testing.T) {
			models := []string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"}
			for _, source := range models {
				answer := protocol.AssistantMessage{Provider: provider, Model: source, Role: "assistant", Content: []map[string]any{
					{"type": "reasoning", "encrypted_content": "sealed-thought"},
					{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "visible"}}},
					{"type": "function_call", "name": "lookup", "call_id": "f", "arguments": "{}"},
				}}
				for _, target := range models {
					_, err := rt.ProviderGenerate(t, harness.GenerateParams{Provider: provider, Model: target, APIKey: "k", BaseURL: api.server.URL,
						Messages: []harness.TurnMessage{{Role: "assistant", Assistant: &answer}, {Role: "tool", ToolCallID: "f", Text: "result-52"}}})
					if err != nil {
						t.Fatal(err)
					}
					body, _ := api.last()
					raw, _ := json.Marshal(body["input"])
					if strings.Contains(string(raw), "sealed-thought") != (source == target) {
						t.Errorf("%s to %s: wrong reasoning in %s", source, target, raw)
					}
					for _, want := range []string{"visible", `"function_call"`, `"function_call_output"`, "result-52"} {
						if !strings.Contains(string(raw), want) {
							t.Fatalf("lost %s in %s", want, raw)
						}
					}
				}
			}
		})
	}
}

func TestPersistentManualCompactionBoundary(t *testing.T) {
	harness.Spec(t, "HAR-013")
	harness.Spec(t, "HAR-035")
	api := newStandIn(t)
	var calls atomic.Int32
	api.answers(func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		n := calls.Add(1)
		input, _ := b["input"].([]any)
		raw, _ := json.Marshal(input)
		if n == 2 {
			if !strings.Contains(string(raw), "compaction_trigger") {
				t.Error("missing trigger")
			}
			writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[{"type":"compaction","encrypted_content":"sealed"}]}`)
			return
		}
		if n == 3 || n == 4 {
			// The continuation must replay the update in its original position.
			var updates int
			for i, v := range input {
				item, _ := v.(map[string]any)
				if item["type"] != "configuration_update" {
					continue
				}
				updates++
				if i == 0 {
					t.Error("update before compaction")
					continue
				}
				prev, _ := input[i-1].(map[string]any)
				reasoning, _ := json.Marshal(item["reasoning"])
				if prev["type"] != "compaction" || string(reasoning) != `{"experimental":{"persistent":{"deadline":"24h"}}}` {
					t.Errorf("unexpected update at %d: %v", i, item)
				}
			}
			if updates != 1 {
				t.Errorf("expected one persistent update, got %d", updates)
			}
		} else if strings.Contains(string(raw), "configuration_update") {
			t.Errorf("unexpected persistent update: %s", raw)
		}
		if n == 3 {
			writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[{"type":"reasoning_deadline","deadline":"2026-12-08T14:00:00Z","reason":"activated"},{"type":"function_call","name":"unknown","call_id":"f","arguments":"{}"}]}`)
			return
		}
		writeStatus(w, 200, nil, persistentAnswer)
	})
	rt, id := persistentActor(t, api)
	sendTurn(t, rt, id, "finish this task")
	var compact protocol.CompactResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/compact", nil, "", &compact)
	if resp.StatusCode != 200 || !compact.Compacted {
		t.Fatal("manual compaction failed")
	}
	rt.Advance(2 * time.Hour)
	sendTurn(t, rt, id, "new task")
	if calls.Load() != 4 || rt.ActorTurn(t, id).DeadlineMs != rt.Now().Add(24*time.Hour).UnixMilli() {
		t.Fatal("new turn lost its cutoff")
	}
	setLevel(t, rt, id, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningLow)})
	sendTurn(t, rt, id, "fixed")
}

func TestOpenAIKeySpendLimitStopsRetries(t *testing.T) {
	harness.Spec(t, "HAR-003")
	api := newStandIn(t)
	var attempts atomic.Int32
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		attempts.Add(1)
		writeStatus(w, 429, nil, `{"error":{"type":"rate_limit_error","code":"api_key_spend_limit_exceeded","message":"monthly cap"}}`)
	})
	rt, id := persistentActor(t, api)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/inputs", protocol.SendInputRequest{Type: "msg", Payload: json.RawMessage(`{"text":"test"}`)}, "", nil)
	rt.WaitActorIdle(t, id)
	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+id, &actor)
	if attempts.Load() != 1 || actor.LastTurn == nil || actor.LastTurn.End != "failed" || !strings.Contains(actor.LastTurn.Reason, "rate_limit") {
		t.Fatalf("spend limit after %d attempts: %+v", attempts.Load(), actor.LastTurn)
	}
}
