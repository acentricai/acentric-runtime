package conformance_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const effortBeta = "mid-conversation-output-config-2026-07-01"

// effortOf is the effort a call to Anthropic was sent with.
func (c anthropicCall) effortOf() string {
	cfg, _ := c.body["output_config"].(map[string]any)
	s, _ := cfg["effort"].(string)
	return s
}

// effortsSaid are the efforts the system messages of a call's conversation set, in order.
func (c anthropicCall) effortsSaid() []string {
	var out []string
	for _, m := range c.messages() {
		if m["role"] != "system" {
			continue
		}
		cfg, _ := m["output_config"].(map[string]any)
		s, _ := cfg["effort"].(string)
		out = append(out, s)
	}
	return out
}

func setLevel(t *testing.T, rt *harness.Runtime, actorID string, model protocol.UpdateActorModel) {
	t.Helper()
	resp := rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+actorID, map[string]any{"model": model}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update actor model: %d", resp.StatusCode)
	}
}

func level(r protocol.Reasoning) *protocol.Reasoning { return &r }
func str(s string) *string                           { return &s }

// nativeEntries are the stored messages of a provider's own in an actor's conversation.
func nativeEntries(t *testing.T, rt *harness.Runtime, actorID string) []map[string]any {
	t.Helper()
	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages?order=asc&limit=1000", &msgs)
	var out []map[string]any
	for _, m := range msgs.Items {
		if m.Role != "native" {
			continue
		}
		var data map[string]any
		_ = json.Unmarshal(m.Data, &data)
		out = append(out, data)
	}
	return out
}

func joined(list []string) string { return strings.Join(list, ",") }

// An actor whose level is changed on Anthropic has a system message that sets it put at the end
// of its conversation, and its calls go on being sent with the level they were sent with, until
// a compaction or a switch of provider.
func TestReasoningLevelChangedMidConversation(t *testing.T) {
	harness.Spec(t, "HAR-033")

	rt := setupHarnessRuntime(t)
	// Turn 3 reports 5000 tokens, past the threshold: turn 4 compacts first.
	stub := newAnthropicStub(t, 100, 100, 5000, 100, 100, 100)
	actorID := anthropicActor(t, rt, stub, "anth-level", 1000, 400)

	// Before its model was called there is nothing kept to lose: the level is the call's own.
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningHigh)})
	if n := nativeEntries(t, rt, actorID); len(n) != 0 {
		t.Fatalf("expected no level message before any call, got %v", n)
	}
	sendTurn(t, rt, actorID, "turn 1")
	if c := stub.all()[0]; c.effortOf() != "high" || strings.Contains(c.beta, effortBeta) {
		t.Fatalf("expected turn 1 sent with effort high and no effort beta, got %q beta %q", c.effortOf(), c.beta)
	}

	// Changed after a call: said in the conversation, and the call's own stays high.
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningLow)})
	sendTurn(t, rt, actorID, "turn 2")
	c := stub.all()[1]
	if c.effortOf() != "high" || joined(c.effortsSaid()) != "low" || !strings.Contains(c.beta, effortBeta) {
		t.Fatalf("expected turn 2 sent with effort high, a system message setting low and the beta, got %q %v beta %q", c.effortOf(), c.effortsSaid(), c.beta)
	}
	// The message is where the level was changed: after turn 1's answer, before turn 2.
	msgs := c.messages()
	at := -1
	for i, m := range msgs {
		if m["role"] == "system" {
			at = i
		}
	}
	if at < 1 || msgs[at-1]["role"] != "assistant" || msgs[at+1]["role"] != "user" {
		t.Fatalf("expected the level message between turn 1's answer and turn 2, got %s", c.raw)
	}
	if blocks, ok := msgs[at]["content"].([]any); !ok || len(blocks) != 0 {
		t.Fatalf("expected the level message to say nothing, got %v", msgs[at])
	}

	// Another change adds another message; the call's own is still high, and so is the
	// compaction call's.
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningMax)})
	// Long enough that the kept part, of 400 tokens, starts with it.
	sendTurn(t, rt, actorID, "turn 3 "+strings.Repeat("context ", 250))
	if c := stub.all()[2]; c.effortOf() != "high" || joined(c.effortsSaid()) != "low,max" {
		t.Fatalf("expected turn 3 sent with effort high and messages low,max, got %q %v", c.effortOf(), c.effortsSaid())
	}
	// Setting it back to what it was is a change too.
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningMedium)})
	sendTurn(t, rt, actorID, "turn 4")
	calls := stub.all()
	if len(calls) != 5 || calls[3].body["compaction"] == nil {
		t.Fatalf("expected a compaction call before turn 4's, got %d calls", len(calls))
	}
	if calls[3].effortOf() != "high" {
		t.Fatalf("expected the compaction call sent with the kept effort high, got %q", calls[3].effortOf())
	}
	// After a compaction the conversation starts anew: calls are sent with the actor's own level.
	if calls[4].effortOf() != "medium" {
		t.Fatalf("expected turn 4 after the compaction sent with the actor's own effort medium, got %q", calls[4].effortOf())
	}

	// A provider that takes a level only with its call: its calls carry the actor's level, and
	// it is sent no message of Anthropic's own.
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Provider: str("fake"), ID: str("fake-default"), Reasoning: level(protocol.ReasoningLow)})
	rt.EnqueueFakeReply("fake", "On fake.")
	sendTurn(t, rt, actorID, "turn 5")
	fakeCalls := rt.FakeProviderRequests("fake")
	last := fakeCalls[len(fakeCalls)-1]
	if last.Reasoning != protocol.ReasoningLow {
		t.Fatalf("expected the fake call sent with low, got %q", last.Reasoning)
	}
	for _, m := range last.Messages {
		if m.Role == "native" {
			t.Fatalf("expected no message of Anthropic's own sent to another provider")
		}
	}
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningHigh)})
	before := len(nativeEntries(t, rt, actorID))
	rt.EnqueueFakeReply("fake", "Still on fake.")
	sendTurn(t, rt, actorID, "turn 6")
	fakeCalls = rt.FakeProviderRequests("fake")
	if last := fakeCalls[len(fakeCalls)-1]; last.Reasoning != protocol.ReasoningHigh || len(nativeEntries(t, rt, actorID)) != before {
		t.Fatalf("expected the fake call sent with the new level high and no level message, got %q", last.Reasoning)
	}

	// Back on Anthropic, whose own level messages are in the conversation: one for the
	// current level is put at the end, and calls are sent with the actor's own level.
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Provider: str("anthropic"), ID: str("claude-sonnet-5-5")})
	natives := nativeEntries(t, rt, actorID)
	lastNative := natives[len(natives)-1]
	if lastNative["provider"] != "anthropic" {
		t.Fatalf("expected an Anthropic level message on coming back, got %v", lastNative)
	}
	sendTurn(t, rt, actorID, "turn 7")
	c = stub.all()[len(stub.all())-1]
	said := c.effortsSaid()
	if c.effortOf() != "high" || len(said) == 0 || said[len(said)-1] != "high" {
		t.Fatalf("expected turn 7 sent with high and its last level message high, got %q %v", c.effortOf(), said)
	}
}

// Each provider that can change its level from a place in a conversation on has its own
// message for it, sent as it is; one that cannot has none.
func TestReasoningChangeMessagesOnTheWire(t *testing.T) {
	harness.Spec(t, "HAR-033")

	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		ChatGPT: &harness.ChatGPTOptions{Issuer: "http://127.0.0.1:1", APIBaseURL: "http://127.0.0.1:1"},
	})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	api := newStandIn(t)

	anth, ok := rt.ProviderReasoningChange(t, "anthropic", "claude-opus-5-5", protocol.ReasoningXHigh)
	if !ok {
		t.Fatalf("expected anthropic to change its level in a conversation")
	}
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		harness.WriteAnthropicStream(t, w, `{"model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	if _, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", APIKey: "k", BaseURL: api.server.URL, Model: "claude-opus-5-5", Reasoning: protocol.ReasoningLow,
		Messages: []harness.TurnMessage{{Role: "user", Text: "one"}, {Role: "native", Native: anth}, {Role: "user", Text: "two"}},
	}); pe != nil {
		t.Fatalf("anthropic call failed: %+v", pe)
	}
	body, headers := api.last()
	got, _ := json.Marshal(body["messages"])
	if string(got) != `[{"content":"one","role":"user"},{"content":[],"output_config":{"effort":"xhigh"},"role":"system"},{"content":"two","role":"user"}]` {
		t.Fatalf("unexpected anthropic messages: %s", got)
	}
	if !strings.Contains(headers.Get("anthropic-beta"), effortBeta) {
		t.Fatalf("expected the effort beta, got %q", headers.Get("anthropic-beta"))
	}
	if cfg, _ := body["output_config"].(map[string]any); cfg["effort"] != "low" {
		t.Fatalf("expected the request's own effort low, got %v", body["output_config"])
	}

	oai, ok := rt.ProviderReasoningChange(t, "openai", "gpt-6.2-sol", protocol.ReasoningMax)
	if !ok {
		t.Fatalf("expected openai to change its level in a conversation")
	}
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		writeStatus(w, 200, nil, responseJSON(`"output":[]`))
	})
	if _, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "openai", APIKey: "k", BaseURL: api.server.URL, Model: "gpt-6.2-sol", Reasoning: protocol.ReasoningLow,
		Messages: []harness.TurnMessage{{Role: "user", Text: "one"}, {Role: "native", Native: oai}},
	}); pe != nil {
		t.Fatalf("openai call failed: %+v", pe)
	}
	body, _ = api.last()
	input, _ := body["input"].([]any)
	got, _ = json.Marshal(input[len(input)-1])
	if string(got) != `{"reasoning":{"effort":"max"},"type":"configuration_update"}` {
		t.Fatalf("unexpected openai level item: %s", got)
	}
	if r, _ := body["reasoning"].(map[string]any); r["effort"] != "low" {
		t.Fatalf("expected the request's own effort low, got %v", body["reasoning"])
	}

	for _, id := range []string{"chatgpt", "fireworks"} {
		if _, ok := rt.ProviderReasoningChange(t, id, "", protocol.ReasoningHigh); ok {
			t.Fatalf("expected %s to take a level only with its call", id)
		}
	}
}

// A switch of provider loses the level kept, even when the actor comes back before calling the
// other: its calls are sent with its own level again, which a message in its conversation says.
func TestReasoningLevelKeptIsLostWithASwitch(t *testing.T) {
	harness.Spec(t, "HAR-033")

	rt := setupHarnessRuntime(t)
	stub := newAnthropicStub(t)
	actorID := anthropicActor(t, rt, stub, "anth-level-switch", 150_000, 20_000)

	sendTurn(t, rt, actorID, "turn 1")
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningLow)})
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Provider: str("fake"), ID: str("fake-default")})
	if n := len(nativeEntries(t, rt, actorID)); n != 1 {
		t.Fatalf("expected one level message after switching away, got %d", n)
	}
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Provider: str("anthropic"), ID: str("claude-sonnet-5-5")})
	if n := len(nativeEntries(t, rt, actorID)); n != 2 {
		t.Fatalf("expected a level message for the current level on coming back, got %d", n)
	}
	sendTurn(t, rt, actorID, "turn 2")
	c := stub.all()[1]
	if c.effortOf() != "low" || joined(c.effortsSaid()) != "low,low" {
		t.Fatalf("expected turn 2 sent with the actor's own low, and messages low,low, got %q %v", c.effortOf(), c.effortsSaid())
	}
}

// A level changed on a provider switched to, before it is called, is that call's own: there is
// nothing kept with it to lose.
func TestReasoningLevelChangedBeforeTheFirstCallAfterASwitch(t *testing.T) {
	harness.Spec(t, "HAR-033")

	rt := setupHarnessRuntime(t)
	stub := newAnthropicStub(t)
	actorID := anthropicActor(t, rt, stub, "anth-level-first", 150_000, 20_000)

	sendTurn(t, rt, actorID, "turn 1")
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Provider: str("fake"), ID: str("fake-default")})
	rt.EnqueueFakeReply("fake", "On fake.")
	sendTurn(t, rt, actorID, "turn 2")
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Provider: str("anthropic"), ID: str("claude-sonnet-5-5")})
	setLevel(t, rt, actorID, protocol.UpdateActorModel{Reasoning: level(protocol.ReasoningHigh)})
	if n := nativeEntries(t, rt, actorID); len(n) != 0 {
		t.Fatalf("expected no level message before Anthropic is called again, got %v", n)
	}
	sendTurn(t, rt, actorID, "turn 3")
	if c := stub.all()[1]; c.effortOf() != "high" || len(c.effortsSaid()) != 0 {
		t.Fatalf("expected turn 3 sent with high and no level message, got %q %v", c.effortOf(), c.effortsSaid())
	}
}
