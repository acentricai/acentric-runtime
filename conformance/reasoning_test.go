package conformance_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// anthropicCall is one request the stub Messages API was sent.
type anthropicCall struct {
	body map[string]any
	beta string
	raw  string
}

// messages are the request's messages.
func (c anthropicCall) messages() []map[string]any {
	raw, _ := c.body["messages"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, m := range raw {
		if mm, ok := m.(map[string]any); ok {
			out = append(out, mm)
		}
	}
	return out
}

// blocks are the content blocks of a message.
func blocksOf(m map[string]any) []map[string]any {
	raw, _ := m["content"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, b := range raw {
		if bb, ok := b.(map[string]any); ok {
			out = append(out, bb)
		}
	}
	return out
}

// thinkingSent is the thinking of every thinking block the request sent back.
func (c anthropicCall) thinkingSent() []string {
	var out []string
	for _, m := range c.messages() {
		for _, b := range blocksOf(m) {
			if b["type"] == "thinking" {
				s, _ := b["thinking"].(string)
				out = append(out, s)
			}
		}
	}
	return out
}

// anthropicStub is a Messages API that answers each call with a thinking block, a text block and
// the given input tokens, and a compaction request with one compaction block. reject, when it
// returns a message, fails the call with a 400 of that message.
type anthropicStub struct {
	t      *testing.T
	mu     sync.Mutex
	calls  []anthropicCall
	tokens []int
	reject func(call anthropicCall) string
	server *httptest.Server
}

func newAnthropicStub(t *testing.T, tokens ...int) *anthropicStub {
	s := &anthropicStub{t: t, tokens: tokens}
	s.server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.server.Close)
	return s
}

func (s *anthropicStub) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/models" {
		_, _ = w.Write([]byte(`{"data":[]}`))
		return
	}
	raw, _ := io.ReadAll(r.Body)
	call := anthropicCall{beta: r.Header.Get("anthropic-beta"), raw: string(raw)}
	_ = json.Unmarshal(raw, &call.body)
	s.mu.Lock()
	s.calls = append(s.calls, call)
	n := len(s.calls)
	reject := s.reject
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if reject != nil {
		if msg := reject(call); msg != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":%q}}`, msg)
			return
		}
	}
	if call.body["compaction"] != nil {
		harness.WriteAnthropicStream(s.t, w, `{"id":"msg_c","type":"message","role":"assistant","model":"claude-sonnet-5-5",
			"content":[{"type":"compaction","content":"Summary of turn one."}],
			"stop_reason":"compaction","usage":{"input_tokens":300,"output_tokens":30}}`)
		return
	}
	s.mu.Lock()
	tokens := 200
	if len(s.tokens) > 0 {
		tokens, s.tokens = s.tokens[0], s.tokens[1:]
	}
	s.mu.Unlock()
	harness.WriteAnthropicStream(s.t, w, fmt.Sprintf(`{"id":"msg_%d","type":"message","role":"assistant","model":"claude-sonnet-5-5",
		"content":[{"type":"thinking","thinking":"THOUGHT-%d","signature":"sig-%d"},{"type":"text","text":"Answer %d."}],
		"stop_reason":"end_turn","usage":{"input_tokens":%d,"output_tokens":20}}`, n, n, n, n, tokens))
}

func (s *anthropicStub) all() []anthropicCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]anthropicCall(nil), s.calls...)
}

// anthropicActor deploys an agent on Anthropic, through the stub, with the given compaction
// numbers for its model, and makes an actor of it.
func anthropicActor(t *testing.T, rt *harness.Runtime, stub *anthropicStub, agent string, threshold, keep int) string {
	t.Helper()
	baseURL := stub.server.URL
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "anthropic", Name: "anth-" + agent, APIKey: "anth-secret", BaseURL: &baseURL,
	}, "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create anthropic account: %d", resp.StatusCode)
	}
	def := protocol.AgentDefinition{
		Providers: []protocol.AgentProviderDef{
			{ID: "anthropic", Compaction: map[string]protocol.ModelCompaction{
				"claude-sonnet-5-5": {ThresholdTokens: &threshold, RetainRecentTokens: &keep},
			}},
			{ID: "fake"},
		},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Reasoning continuity agent."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	code := "// " + agent
	rt.RegisterScriptedBundle(code, def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: agent, Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code,
	}, "", nil)
	var created protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/"+agent+"/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "anthropic", ID: "claude-sonnet-5-5", Reasoning: protocol.ReasoningMedium},
	}, "", &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create actor: %d", resp.StatusCode)
	}
	return created.Actor.ID
}

// sendTurn sends an actor one message and waits for its turn to end well.
func sendTurn(t *testing.T, rt *harness.Runtime, actorID, text string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"text": text})
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: payload,
	}, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send input: %d", resp.StatusCode)
	}
	rt.WaitActorIdle(t, actorID)
	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+actorID, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected turn %q to end ok, got %+v", text, actor.LastTurn)
	}
}

// seqOfInput is where the input of the given text was stored.
func seqOfInput(t *testing.T, rt *harness.Runtime, actorID, text string) int64 {
	t.Helper()
	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages?order=asc&limit=1000", &msgs)
	for _, m := range msgs.Items {
		if m.Role == "input" && strings.Contains(string(m.Data), text) {
			return m.Seq
		}
	}
	t.Fatalf("no input %q stored", text)
	return 0
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// A conversation compacted by Anthropic keeps the reasoning of the turns it keeps: the older
// part is replaced by the provider's signed compaction block, the kept turns follow it unchanged,
// thinking included, and every later call says it starts with a compaction.
func TestAnthropicNativeCompactionKeepsReasoning(t *testing.T) {
	harness.Spec(t, "HAR-021")
	harness.Spec(t, "HAR-023")
	harness.Spec(t, "HAR-027")

	rt := setupHarnessRuntime(t)
	stub := newAnthropicStub(t, 100, 5000, 200, 200)
	actorID := anthropicActor(t, rt, stub, "anth-compact", 1000, 400)

	sendTurn(t, rt, actorID, "turn 1")
	// Long enough that the kept part, of 400 tokens, starts with it.
	sendTurn(t, rt, actorID, "turn 2 "+strings.Repeat("context ", 250))
	calls := stub.all()
	if len(calls) != 2 || !hasString(calls[1].thinkingSent(), "THOUGHT-1") {
		t.Fatalf("expected turn 2 to send turn 1's thinking back, got %d calls, thinking %v", len(calls), calls[len(calls)-1].thinkingSent())
	}
	if strings.Contains(calls[1].beta, "compact-") {
		t.Fatalf("expected no compaction beta before any compaction, got %q", calls[1].beta)
	}

	// Turn 2 reported 5000 tokens, past the threshold of 1000: turn 3 compacts first.
	sendTurn(t, rt, actorID, "turn 3")
	calls = stub.all()
	if len(calls) != 4 {
		t.Fatalf("expected a compaction call and turn 3's call, got %d calls", len(calls))
	}
	compact, next := calls[2], calls[3]
	if c, _ := compact.body["compaction"].(map[string]any); c["type"] != "summarize" {
		t.Fatalf("expected the compaction call to ask to summarize, got %s", compact.raw)
	}
	if !strings.Contains(compact.beta, "compact-2026-09-04") {
		t.Fatalf("expected the compaction beta on the compaction call, got %q", compact.beta)
	}
	// The actor's own call asks: the same instructions and tools as its turns.
	if fmt.Sprint(compact.body["system"]) != fmt.Sprint(calls[1].body["system"]) || fmt.Sprint(compact.body["tools"]) != fmt.Sprint(calls[1].body["tools"]) {
		t.Fatalf("expected the compaction call to carry the actor's own instructions and tools")
	}
	if len(compact.messages()) != 2 || !hasString(compact.thinkingSent(), "THOUGHT-1") {
		t.Fatalf("expected the compaction call to be sent turn 1 with its thinking, got %s", compact.raw)
	}

	var comps protocol.CompactionListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
	if len(comps.Items) != 1 || comps.Items[0].Kind != protocol.CompactionOlder {
		t.Fatalf("expected one compaction of the older part, got %+v", comps.Items)
	}
	turn2 := seqOfInput(t, rt, actorID, "turn 2")
	if comps.Items[0].KeepFromSeq != turn2 {
		t.Fatalf("expected the kept part to start at turn 2 (seq %d), got %d", turn2, comps.Items[0].KeepFromSeq)
	}

	assertCompactedCall := func(call anthropicCall, wantThinking ...string) {
		t.Helper()
		msgs := call.messages()
		if len(msgs) == 0 || msgs[0]["role"] != "assistant" {
			t.Fatalf("expected the call to start with the compaction, got %s", call.raw)
		}
		first := blocksOf(msgs[0])
		if len(first) != 1 || first[0]["type"] != "compaction" || first[0]["content"] != "Summary of turn one." {
			t.Fatalf("expected the provider's compaction block, unchanged, first, got %+v", first)
		}
		if !strings.Contains(call.beta, "compact-2026-09-04") {
			t.Fatalf("expected the compaction beta on a call that starts compacted, got %q", call.beta)
		}
		thinking := call.thinkingSent()
		if hasString(thinking, "THOUGHT-1") {
			t.Fatalf("expected the compacted turn's thinking not to be sent, got %v", thinking)
		}
		for _, want := range wantThinking {
			if !hasString(thinking, want) {
				t.Fatalf("expected kept thinking %s to be sent, got %v", want, thinking)
			}
		}
		for _, m := range msgs {
			for _, b := range blocksOf(m) {
				if b["type"] == "thinking" && b["signature"] == nil {
					t.Fatalf("expected thinking sent back with its signature, got %+v", b)
				}
			}
		}
	}
	// Turn 2's thinking is kept across the compaction.
	assertCompactedCall(next, "THOUGHT-2")

	sendTurn(t, rt, actorID, "turn 4")
	calls = stub.all()
	if len(calls) != 5 {
		t.Fatalf("expected one call for turn 4, got %d calls", len(calls))
	}
	assertCompactedCall(calls[4], "THOUGHT-2", "THOUGHT-4")

	// [HAR-014] On another provider the compaction block is sent as a portable summary, and no
	// Anthropic thinking is sent.
	resp := rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+actorID, map[string]any{
		"model": map[string]any{"provider": "fake", "id": "fake-default", "reasoning": "low"},
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("switch to fake: %d", resp.StatusCode)
	}
	rt.EnqueueFakeReply("fake", "Answer on fake.")
	sendTurn(t, rt, actorID, "turn 5")
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) != 1 {
		t.Fatalf("expected one call on fake, got %d", len(reqs))
	}
	msgs := reqs[0].Messages
	if len(msgs) == 0 || msgs[0].Role != "user" || !strings.Contains(msgs[0].Text, "Summary of turn one.") || !strings.Contains(msgs[0].Text, "<summary>") {
		t.Fatalf("expected the compaction sent to fake as a portable summary, got %+v", msgs)
	}
	for _, m := range msgs {
		if m.Assistant == nil {
			continue
		}
		raw, _ := json.Marshal(m.Assistant.Content)
		if strings.Contains(string(raw), "THOUGHT-") || strings.Contains(string(raw), "compaction") {
			t.Fatalf("expected Anthropic's answers sent to fake without thinking, got %s", raw)
		}
	}
}

// Thinking a provider will not take is left out, and the call made once more: from then on,
// what came before is sent without its reasoning, and what comes after with it.
func TestAnthropicStaleReasoningRetriedWithout(t *testing.T) {
	harness.Spec(t, "HAR-023")

	rt := setupHarnessRuntime(t)
	stub := newAnthropicStub(t)
	rejected := 0
	stub.reject = func(call anthropicCall) string {
		if hasString(call.thinkingSent(), "THOUGHT-1") {
			rejected++
			return "messages.1.content.0: this thinking block is bound to a different conversation"
		}
		return ""
	}
	actorID := anthropicActor(t, rt, stub, "anth-stale", 150_000, 20_000)

	sendTurn(t, rt, actorID, "turn 1")
	sendTurn(t, rt, actorID, "turn 2")
	calls := stub.all()
	if rejected != 1 || len(calls) != 3 {
		t.Fatalf("expected one refused call and one retried, got %d refused, %d calls", rejected, len(calls))
	}
	if thinking := calls[2].thinkingSent(); len(thinking) != 0 {
		t.Fatalf("expected the retry without thinking, got %v", thinking)
	}
	sendTurn(t, rt, actorID, "turn 3")
	calls = stub.all()
	if len(calls) != 4 || rejected != 1 {
		t.Fatalf("expected turn 3 in one call, got %d calls, %d refused", len(calls), rejected)
	}
	if thinking := calls[3].thinkingSent(); len(thinking) != 1 || thinking[0] != "THOUGHT-3" {
		t.Fatalf("expected only the thinking after the refusal sent back, got %v", thinking)
	}
}

// Every Anthropic call asks for thinking tied to a change to be dropped, not refused.
func TestAnthropicAsksForStaleThinkingDropped(t *testing.T) {
	t.Run("Thinking tied to a change is dropped", func(t *testing.T) {
		rt := setupHarnessRuntime(t)
		stub := newAnthropicStub(t)
		actorID := anthropicActor(t, rt, stub, "anth-drop", 150_000, 20_000)
		sendTurn(t, rt, actorID, "turn 1")
		sendTurn(t, rt, actorID, "turn 2")
		for i, call := range stub.all() {
			thinking, _ := call.body["thinking"].(map[string]any)
			binding, _ := thinking["block_binding"].(map[string]any)
			if binding["prefix_mismatch_behavior"] != "drop_block" {
				t.Fatalf("call %d: expected drop_block, got thinking %v", i, thinking)
			}
			if !strings.Contains(call.beta, "thinking-binding-controls-2026-08-01") {
				t.Fatalf("call %d: expected the binding beta, got %q", i, call.beta)
			}
		}
	})
}

// A failure the provider says is about reasoning is classified so.
func TestAnthropicClassifiesStaleReasoning(t *testing.T) {

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	stub := newAnthropicStub(t)
	stub.reject = func(anthropicCall) string { return "thinking block is bound to a different conversation" }
	_, pErr := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", APIKey: "anth-secret", BaseURL: stub.server.URL, Model: "claude-sonnet-5-5",
		Messages: []harness.TurnMessage{{Role: "user", Text: "hi"}},
	})
	if pErr == nil || pErr.Kind != protocol.FailureStaleReasoning || pErr.Retryable {
		t.Fatalf("expected stale_reasoning, got %+v", pErr)
	}
	stub.reject = func(anthropicCall) string { return "prompt is too long: 250000 tokens > 200000 maximum" }
	_, pErr = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", APIKey: "anth-secret", BaseURL: stub.server.URL, Model: "claude-sonnet-5-5",
		Messages: []harness.TurnMessage{{Role: "user", Text: "hi"}},
	})
	if pErr == nil || pErr.Kind != protocol.FailureContextLength {
		t.Fatalf("expected context_length, got %+v", pErr)
	}
}

// Both adapters replay encrypted reasoning. OpenAI takes a trigger, ChatGPT a threshold.
func TestOpenAICompactionTriggerKeepsEncryptedReasoning(t *testing.T) {
	harness.Spec(t, "HAR-027")
	api := newStandIn(t)
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		ChatGPT: &harness.ChatGPTOptions{Issuer: api.server.URL, APIBaseURL: api.server.URL},
	})
	api.answers(func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		fmt.Fprintf(w, `{"object":"response","model":%q,"status":"completed",
            "output":[{"type":"compaction","id":"cmp_1","encrypted_content":"OPAQUE"}],
            "usage":{"input_tokens":900,"output_tokens":40}}`, body["model"])
	})
	for _, tc := range []struct{ provider, model string }{
		{"openai", "gpt-6.2-sol"},
		{"openai", "gpt-6.3-astra"},
		{"chatgpt", "gpt-6.3-astra"},
	} {
		t.Run(tc.provider+"/"+tc.model, func(t *testing.T) {
			provider, model := tc.provider, tc.model
			reasoning := protocol.AssistantMessage{Role: "assistant", Provider: provider, Format: "openai-responses", Model: model,
				Content: []map[string]any{
					{"type": "reasoning", "id": "rs_1", "encrypted_content": "ENCRYPTED-1", "summary": []any{}},
					{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Done."}}},
				}}
			res, pErr := rt.ProviderGenerate(t, harness.GenerateParams{
				Provider: provider, APIKey: "oai-secret", BaseURL: api.server.URL, Model: model,
				Reasoning: protocol.ReasoningMedium, Compact: true,
				Messages: []harness.TurnMessage{{Role: "user", Text: "do it"}, {Role: "assistant", Assistant: &reasoning}, {Role: "user", Text: "next"}},
			})
			if pErr != nil {
				t.Fatalf("compaction: %+v", pErr)
			}
			body, _ := api.last()
			if body["store"] != false {
				t.Fatalf("expected store: false, got %v", body["store"])
			}
			if include, _ := body["include"].([]any); len(include) != 1 || include[0] != "reasoning.encrypted_content" {
				t.Fatalf("expected encrypted reasoning included, got %v", body["include"])
			}
			input, _ := body["input"].([]any)
			if len(input) == 0 {
				t.Fatalf("expected input, got %v", body)
			}
			last, _ := input[len(input)-1].(map[string]any)
			if provider == "openai" {
				if last["type"] != "compaction_trigger" || body["context_management"] != nil {
					t.Fatalf("expected a final compaction trigger, got %v", body)
				}
			} else {
				management, _ := json.Marshal(body["context_management"])
				if last["type"] == "compaction_trigger" || string(management) != `[{"compact_threshold":1000,"type":"compaction"}]` {
					t.Fatalf("expected threshold compaction, got %v", body)
				}
			}
			raw, _ := json.Marshal(input)
			if !strings.Contains(string(raw), "ENCRYPTED-1") {
				t.Fatalf("expected the earlier reasoning sent back encrypted, got %s", raw)
			}
			block, ok := rt.ProviderCompacted(t, provider, res.Message)
			if !ok || len(block.Content) != 1 || block.Content[0]["encrypted_content"] != "OPAQUE" {
				t.Fatalf("expected the one compaction item, got %+v %v", block, ok)
			}
		})
	}
}

// fakeActor deploys an agent on the fake provider with the given compaction numbers.
func fakeActor(t *testing.T, rt *harness.Runtime, agent, instructions string, threshold, keep int) string {
	t.Helper()
	cmp := protocol.ModelCompaction{}
	if threshold > 0 {
		cmp.ThresholdTokens = &threshold
	}
	if keep > 0 {
		cmp.RetainRecentTokens = &keep
	}
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake", Compaction: map[string]protocol.ModelCompaction{"fake-default": cmp}}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: instructions},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	code := "// " + agent + " " + instructions
	rt.RegisterScriptedBundle(code, def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: agent, Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code,
	}, "", nil)
	var created protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/"+agent+"/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &created)
	return created.Actor.ID
}

// A model given tools in its conversation keeps its reasoning when its tools change: its calls
// go on being sent with the tools they were sent with.
func TestToolsChangeInPlace(t *testing.T) {
	t.Run("A change of tools is made in place where the model takes it", func(t *testing.T) {
		rt := setupHarnessRuntime(t)
		rt.SetFakeToolsInPlace("fake", true)
		deploy := func(names ...string) {
			var tools []protocol.AgentToolDef
			for _, n := range names {
				tools = append(tools, protocol.AgentToolDef{Name: n, Description: "The " + n + " tool.", Schema: map[string]any{"type": "object"}})
			}
			def := protocol.AgentDefinition{
				Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
				Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Tools agent."},
				Tools:        tools,
				Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
			}
			code := "// tools " + strings.Join(names, ",")
			rt.RegisterScriptedBundle(code, def, nil, nil, nil)
			rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
				Agent: "toolsy", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code,
			}, "", nil)
		}
		given := func(req harness.RecordedRequestSummary) []string {
			var out []string
			for _, m := range req.Messages {
				if m.Role == "native" && m.Native["type"] == "additional_tools" {
					for _, n := range m.Native["tools"].([]any) {
						out = append(out, n.(string))
					}
				}
			}
			return out
		}
		deploy("wait", "ring")
		var created protocol.CreateActorResponse
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/toolsy/actors", protocol.CreateActorRequest{
			Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		}, "", &created)
		actorID := created.Actor.ID
		rt.EnqueueFakeReply("fake", "Answer 1.")
		sendTurn(t, rt, actorID, "turn 1")

		// A tool added is given in the conversation; the call's own tools stay as they were.
		deploy("wait", "ring", "chime")
		rt.EnqueueFakeReply("fake", "Answer 2.")
		sendTurn(t, rt, actorID, "turn 2")
		reqs := rt.FakeProviderRequests("fake")
		turn2 := reqs[len(reqs)-1]
		if strings.Join(turn2.ToolNames, ",") != "wait,ring,schedule,stop" || strings.Join(given(turn2), ",") != "chime" || turn2.AllowedTools != nil {
			t.Fatalf("expected chime given in place, got tools %v, given %v, allowed %v", turn2.ToolNames, given(turn2), turn2.AllowedTools)
		}
		if got := reasoningSent(turn2); len(got) != 1 {
			t.Fatalf("expected turn 1's reasoning kept, got %v", got)
		}

		// A tool taken away is left out of what the model may call.
		deploy("wait", "chime")
		rt.EnqueueFakeReply("fake", "Answer 3.")
		sendTurn(t, rt, actorID, "turn 3")
		reqs = rt.FakeProviderRequests("fake")
		turn3 := reqs[len(reqs)-1]
		if strings.Join(turn3.ToolNames, ",") != "wait,ring,schedule,stop" || strings.Join(given(turn3), ",") != "chime" || strings.Join(turn3.AllowedTools, ",") != "wait,chime,schedule,stop" {
			t.Fatalf("expected ring not allowed, got tools %v, given %v, allowed %v", turn3.ToolNames, given(turn3), turn3.AllowedTools)
		}
		if got := reasoningSent(turn3); len(got) != 2 {
			t.Fatalf("expected the reasoning of turns 1 and 2 kept, got %v", got)
		}

		// On a model that does not take them, the call's own tools are those offered now, and
		// the change drops the reasoning before it.
		rt.SetFakeToolsInPlace("fake", false)
		rt.EnqueueFakeReply("fake", "Answer 4.")
		sendTurn(t, rt, actorID, "turn 4")
		reqs = rt.FakeProviderRequests("fake")
		turn4 := reqs[len(reqs)-1]
		if strings.Join(turn4.ToolNames, ",") != "wait,chime,schedule,stop" || turn4.AllowedTools != nil || len(reasoningSent(turn4)) != 0 {
			t.Fatalf("expected the tools offered now, and the reasoning dropped, got %v, %v, %v", turn4.ToolNames, turn4.AllowedTools, reasoningSent(turn4))
		}
	})
}

// reasoningSent is the reasoning of every answer a recorded call sent back.
func reasoningSent(req harness.RecordedRequestSummary) []string {
	var out []string
	for _, m := range req.Messages {
		if m.Assistant == nil {
			continue
		}
		for _, b := range m.Assistant.Content {
			if b["type"] == "reasoning" {
				s, _ := b["text"].(string)
				out = append(out, s)
			}
		}
	}
	return out
}

// A model whose reasoning is not bound to what came before it keeps it when its instructions change.
func TestUnboundReasoningSurvivesFingerprintChange(t *testing.T) {
	harness.Spec(t, "HAR-023")

	rt := setupHarnessRuntime(t)
	rt.SetFakeBindsReasoning("fake", false)
	actorID := fakeActor(t, rt, "unbound", "Instructions v1.", 0, 0)
	rt.EnqueueFakeReply("fake", "Answer 1.")
	sendTurn(t, rt, actorID, "turn 1")

	fakeActor(t, rt, "unbound", "Instructions v2.", 0, 0)
	rt.EnqueueFakeReply("fake", "Answer 2.")
	sendTurn(t, rt, actorID, "turn 2")
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) != 2 || !strings.Contains(reqs[1].SystemPrompt, "Instructions v2.") {
		t.Fatalf("expected turn 2 on the new instructions, got %d calls", len(reqs))
	}
	if got := reasoningSent(reqs[1]); len(got) != 1 {
		t.Fatalf("expected turn 1's reasoning kept on a model that does not bind it, got %v", got)
	}
}

// A summary the provider did not write leaves the provider unable to take the kept turns'
// reasoning on a model that binds it: they are sent without it, and the turns after with it.
func TestSummaryCompactionLeavesOutBoundReasoning(t *testing.T) {
	harness.Spec(t, "HAR-021")
	harness.Spec(t, "HAR-023")

	rt := setupHarnessRuntime(t)
	actorID := fakeActor(t, rt, "summarized", "Summary agent.", 1000, 400)
	rt.EnqueueFakeReplyWithUsage("fake", "Answer 1.", protocol.Usage{TotalInput: 50, Output: 10})
	sendTurn(t, rt, actorID, "turn 1")
	rt.EnqueueFakeReplyWithUsage("fake", "Answer 2.", protocol.Usage{TotalInput: 5000, Output: 10})
	sendTurn(t, rt, actorID, "turn 2 "+strings.Repeat("context ", 250))

	rt.ResetFakeRequests("fake")
	rt.EnqueueFakeReply("fake", "Summary of turn one.")
	rt.EnqueueFakeReply("fake", "Answer 3.")
	sendTurn(t, rt, actorID, "turn 3")
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) != 2 || reqs[0].SystemPrompt == reqs[1].SystemPrompt || reqs[0].Compact {
		t.Fatalf("expected a written summary, then turn 3, got %d calls", len(reqs))
	}
	var comps protocol.CompactionListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
	if len(comps.Items) != 1 || comps.Items[0].Kind != protocol.CompactionSummary || comps.Items[0].KeepFromSeq != seqOfInput(t, rt, actorID, "turn 2") {
		t.Fatalf("expected a summary keeping turn 2 on, got %+v", comps.Items)
	}
	turn3 := reqs[1]
	if !strings.Contains(turn3.Messages[0].Text, "Summary of turn one.") {
		t.Fatalf("expected the summary first, got %+v", turn3.Messages[0])
	}
	if got := reasoningSent(turn3); len(got) != 0 {
		t.Fatalf("expected the kept turn sent without reasoning, got %v", got)
	}
	sawAnswer2 := false
	for _, m := range turn3.Messages {
		if m.Assistant != nil && strings.Contains(fmt.Sprint(m.Assistant.Content), "Answer 2.") {
			sawAnswer2 = true
		}
	}
	if !sawAnswer2 {
		t.Fatalf("expected the kept turn's answer still sent")
	}

	rt.EnqueueFakeReply("fake", "Answer 4.")
	sendTurn(t, rt, actorID, "turn 4")
	reqs = rt.FakeProviderRequests("fake")
	if got := reasoningSent(reqs[len(reqs)-1]); len(got) != 1 {
		t.Fatalf("expected turn 3's reasoning sent back after the summary, got %v", got)
	}
}

// A provider that compacts all it is sent is asked by the actor's own call; its compaction is
// sent on, after the newest of the user's messages, and the turns after it keep their reasoning.
func TestNativeCompactionOfAllKeepsLaterReasoning(t *testing.T) {
	harness.Spec(t, "HAR-021")
	harness.Spec(t, "HAR-027")

	rt := setupHarnessRuntime(t)
	rt.SetFakeCompaction("fake", protocol.CompactionAll)
	actorID := fakeActor(t, rt, "native-all", "Native agent.", 1000, 400)
	rt.EnqueueFakeReplyWithUsage("fake", "Answer 1.", protocol.Usage{TotalInput: 50, Output: 10})
	sendTurn(t, rt, actorID, "turn 1")
	rt.EnqueueFakeReplyWithUsage("fake", "Answer 2.", protocol.Usage{TotalInput: 5000, Output: 10})
	sendTurn(t, rt, actorID, "turn 2 "+strings.Repeat("context ", 250))

	rt.ResetFakeRequests("fake")
	rt.EnqueueFakeContent("fake", []map[string]any{
		{"type": "reasoning", "text": "thinking about compacting"},
		{"type": "compaction", "encrypted": "OPAQUE"},
	}, protocol.Usage{TotalInput: 300, Output: 20})
	rt.EnqueueFakeReply("fake", "Answer 3.")
	sendTurn(t, rt, actorID, "turn 3")
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) != 2 || !reqs[0].Compact || reqs[0].SystemPrompt != reqs[1].SystemPrompt {
		t.Fatalf("expected the actor's own call to compact, then turn 3, got %d calls", len(reqs))
	}
	if got := reasoningSent(reqs[0]); len(got) != 2 {
		t.Fatalf("expected the compaction call sent the turns' reasoning, got %v", got)
	}
	var comps protocol.CompactionListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
	if len(comps.Items) != 1 || comps.Items[0].Kind != protocol.CompactionAll {
		t.Fatalf("expected one compaction of all, got %+v", comps.Items)
	}
	msgs := reqs[1].Messages
	if len(msgs) < 2 || msgs[0].Role != "user" || !strings.Contains(msgs[0].Text, "turn 3") {
		t.Fatalf("expected the newest user message kept first, got %+v", msgs)
	}
	if msgs[1].Assistant == nil || len(msgs[1].Assistant.Content) != 1 || msgs[1].Assistant.Content[0]["encrypted"] != "OPAQUE" {
		t.Fatalf("expected the compaction item, alone, after it, got %+v", msgs[1])
	}

	rt.EnqueueFakeReply("fake", "Answer 4.")
	sendTurn(t, rt, actorID, "turn 4")
	reqs = rt.FakeProviderRequests("fake")
	if got := reasoningSent(reqs[len(reqs)-1]); len(got) != 1 {
		t.Fatalf("expected turn 3's reasoning sent back after the compaction, got %v", got)
	}
}

// A compaction asked for keeps the recent part, and one that fails leaves the conversation as it was.
func TestManualCompactionKeepsRecentPartAndFailsCleanly(t *testing.T) {
	harness.Spec(t, "HAR-013")

	rt := setupHarnessRuntime(t)
	actorID := fakeActor(t, rt, "manual", "Manual agent.", 0, 400)
	rt.EnqueueFakeReply("fake", "Answer 1.")
	sendTurn(t, rt, actorID, "turn 1")

	var res protocol.CompactResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/compact", nil, "", &res)
	if resp.StatusCode != http.StatusOK || res.Compacted {
		t.Fatalf("expected nothing to compact while all of it is recent, got %d %+v", resp.StatusCode, res)
	}

	rt.EnqueueFakeReply("fake", "Answer 2.")
	sendTurn(t, rt, actorID, "turn 2 "+strings.Repeat("context ", 250))
	var before protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &before)

	rt.EnqueueFakeError("fake", protocol.FailureInvalidRequest, false, "bad request")
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/compact", nil, "", nil)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected a failed compaction to fail, got %d", resp.StatusCode)
	}
	var comps protocol.CompactionListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
	var after protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &after)
	if len(comps.Items) != 0 || len(after.Items) != len(before.Items) {
		t.Fatalf("expected a failed compaction to store nothing, got %d compactions, %d → %d messages", len(comps.Items), len(before.Items), len(after.Items))
	}

	rt.EnqueueFakeReply("fake", "Summary of turn one.")
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/compact", nil, "", &res)
	if resp.StatusCode != http.StatusOK || !res.Compacted || res.Compaction == nil {
		t.Fatalf("expected compacted, got %d %+v", resp.StatusCode, res)
	}
	if want := seqOfInput(t, rt, actorID, "turn 2"); res.Compaction.KeepFromSeq != want {
		t.Fatalf("expected the recent part, from turn 2 (seq %d), kept, got %d", want, res.Compaction.KeepFromSeq)
	}
}

// Every stored message is sent, however many there are.
func TestLongConversationSentWhole(t *testing.T) {
	harness.Spec(t, "HAR-014")

	rt := setupHarnessRuntime(t)
	actorID := fakeActor(t, rt, "long", "Long agent.", 0, 0)
	for i := range 1200 {
		rt.AppendActorMessage(t, actorID, "input", map[string]string{"text": fmt.Sprintf("m%d", i)})
	}
	rt.EnqueueFakeReply("fake", "Read them all.")
	sendTurn(t, rt, actorID, "last")
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) != 1 || len(reqs[0].Messages) != 1201 || reqs[0].Messages[0].Text != "m0" {
		t.Fatalf("expected all 1201 messages sent from the first, got %d", len(reqs[len(reqs)-1].Messages))
	}
}
