package conformance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// turnsAgent deploys an agent named name with the given tools, and makes one actor of it.
func turnsAgent(t *testing.T, rt *harness.Runtime, name string, tools []protocol.AgentToolDef, onTool func(string, json.RawMessage, func(string) (string, bool, error)) protocol.CallOutcome) string {
	t.Helper()
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: name},
		Tools:        tools,
		Inputs:       []protocol.AgentInputDef{{Type: "go", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// "+name, def, onTool, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: name, Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// " + name,
	}, "", nil)
	var created protocol.CreateActorResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/"+name+"/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create actor of %s: %d", name, resp.StatusCode)
	}
	return created.Actor.ID
}

func sendGo(t *testing.T, rt *harness.Runtime, actorID, payload string) {
	t.Helper()
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(payload),
	}, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send input: %d", resp.StatusCode)
	}
}

func lastTurnOf(t *testing.T, rt *harness.Runtime, actorID string) protocol.TurnEnd {
	t.Helper()
	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+actorID, &actor)
	if actor.LastTurn == nil {
		t.Fatalf("actor %s has no last turn (status %s)", actorID, actor.Status)
	}
	return *actor.LastTurn
}

func messagesOf(t *testing.T, rt *harness.Runtime, actorID string) []protocol.ConversationEntry {
	t.Helper()
	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages?order=asc&limit=200", &msgs)
	return msgs.Items
}

// sentText is all a model call was sent, as text.
func sentText(req harness.RecordedRequestSummary) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Text)
		if m.Assistant != nil {
			raw, _ := json.Marshal(m.Assistant.Content)
			b.Write(raw)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// A turn the model declines ends refused, and what it began with is kept but never sent again.
func TestRefusedTurnIsLeftOut(t *testing.T) {
	harness.Spec(t, "HAR-029")

	rt := setupHarnessRuntime(t)
	actorID := turnsAgent(t, rt, "refuser", nil, nil)

	rt.EnqueueFakeReply("fake", "Glad to help.")
	sendGo(t, rt, actorID, `{"ask":"kept-question"}`)
	rt.WaitActorIdle(t, actorID)

	rt.EnqueueFakeStop("fake", "refusal", "declined-answer")
	sendGo(t, rt, actorID, `{"ask":"refused-question"}`)
	rt.WaitActorIdle(t, actorID)
	if end := lastTurnOf(t, rt, actorID); end.End != "refused" || end.Reason != "The model declined" {
		t.Fatalf("expected the turn to end refused, got %+v", end)
	}

	// Kept, and marked: the declined turn's message and answer, not the turn before.
	for _, m := range messagesOf(t, rt, actorID) {
		data := string(m.Data)
		refused := strings.Contains(data, "refused-question") || strings.Contains(data, "declined-answer")
		if refused != m.LeftOut {
			t.Fatalf("entry %d (%s) leftOut=%v: %s", m.Seq, m.Role, m.LeftOut, data)
		}
	}

	rt.EnqueueFakeReply("fake", "Next answer.")
	sendGo(t, rt, actorID, `{"ask":"next-question"}`)
	rt.WaitActorIdle(t, actorID)
	if end := lastTurnOf(t, rt, actorID); end.End != "ok" {
		t.Fatalf("expected the next turn to end ok, got %+v", end)
	}
	reqs := rt.FakeProviderRequests("fake")
	sent := sentText(reqs[len(reqs)-1])
	if strings.Contains(sent, "refused-question") || strings.Contains(sent, "declined-answer") {
		t.Fatalf("the declined turn was sent to the model again:\n%s", sent)
	}
	if !strings.Contains(sent, "kept-question") || !strings.Contains(sent, "next-question") {
		t.Fatalf("expected the other turns to be sent:\n%s", sent)
	}
}

// A restart that cuts off the model's call makes it again, five times; the sixth ends the turn.
func TestModelCallCutOffByRestarts(t *testing.T) {
	harness.Spec(t, "HAR-030")

	rt := setupHarnessRuntime(t)
	var charged atomic.Int32
	actorID := turnsAgent(t, rt, "restarts", []protocol.AgentToolDef{
		{Name: "charge_card", Description: "Charges", Schema: map[string]any{"type": "object"}},
	}, func(string, json.RawMessage, func(string) (string, bool, error)) protocol.CallOutcome {
		charged.Add(1)
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"charged"`)}
	})
	rt.EnqueueFakeReply("fake", "First.")
	sendGo(t, rt, actorID, `{}`)
	rt.WaitActorIdle(t, actorID)

	// Cut off four times before: made again, and answered, which counts them no more.
	rt.SeedModelCutOff(t, actorID, 4)
	rt.EnqueueFakeReply("fake", "Made again.")
	rt.RecoverActor(t, actorID)
	if end := lastTurnOf(t, rt, actorID); end.End != "ok" {
		t.Fatalf("expected the call made again to end the turn ok, got %+v", end)
	}
	if got := rt.ActorTurn(t, actorID).CutOffs; got != 0 {
		t.Fatalf("expected an answered call to count no cut-offs, got %d", got)
	}

	// Cut off five times before: the sixth is not made again.
	rt.SeedModelCutOff(t, actorID, 5)
	before := len(rt.FakeProviderRequests("fake"))
	rt.RecoverActor(t, actorID)
	end := lastTurnOf(t, rt, actorID)
	if end.End != "failed" || end.Reason != "The call of the model was cut off by a restart 6 times" {
		t.Fatalf("expected the turn to fail on its sixth cut-off, got %+v", end)
	}
	if after := len(rt.FakeProviderRequests("fake")); after != before {
		t.Fatalf("expected no call of the model, got %d", after-before)
	}

	// A restart while tools ran is not a cut-off of the model's call.
	rt.SeedModelCutOff(t, actorID, 5)
	rt.SeedPendingCrash(t, actorID, []harness.PendingCrashCall{
		{CallID: "owed_1", ToolName: "charge_card", ArgsJSON: json.RawMessage(`{}`)},
	})
	rt.EnqueueFakeReply("fake", "After the tools.")
	started := rt.ActorTurn(t, actorID).StartSeq
	rt.RecoverActor(t, actorID)
	if end := lastTurnOf(t, rt, actorID); end.End != "ok" {
		t.Fatalf("expected a turn cut off in its tools to go on, got %+v", end)
	}
	if got := rt.ActorTurn(t, actorID).StartSeq; got != started {
		t.Fatalf("expected the same turn to go on, from %d, but a turn started at %d", started, got)
	}
	if charged.Load() != 0 {
		t.Fatalf("a call that is not retry-safe was made again")
	}
}

// A turn goes on for as long as the model calls tools.
func TestTurnHasNoStepCap(t *testing.T) {
	harness.Spec(t, "HAR-031")

	rt := setupHarnessRuntime(t)
	var calls atomic.Int32
	actorID := turnsAgent(t, rt, "stepper", []protocol.AgentToolDef{
		{Name: "step", Description: "A step", Schema: map[string]any{"type": "object"}, RetrySafe: true},
	}, func(string, json.RawMessage, func(string) (string, bool, error)) protocol.CallOutcome {
		calls.Add(1)
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"stepped"`)}
	})
	const steps = 80
	for i := range steps {
		rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: fmt.Sprintf("s%d", i), Name: "step", Arguments: json.RawMessage(`{}`)})
	}
	rt.EnqueueFakeReply("fake", "All steps done.")
	sendGo(t, rt, actorID, `{}`)
	rt.WaitActorIdle(t, actorID)
	if end := lastTurnOf(t, rt, actorID); end.End != "ok" {
		t.Fatalf("expected the turn to end ok after %d steps, got %+v", steps, end)
	}
	if calls.Load() != steps {
		t.Fatalf("expected %d calls, got %d", steps, calls.Load())
	}

	// An answer cut short by its length ends the turn as any other.
	rt.EnqueueFakeStop("fake", "length", "Cut sh")
	sendGo(t, rt, actorID, `{}`)
	rt.WaitActorIdle(t, actorID)
	if end := lastTurnOf(t, rt, actorID); end.End != "ok" {
		t.Fatalf("expected an answer stopped by its length to end the turn ok, got %+v", end)
	}
}

// A call's result is kept as it ends: a restart before the others end neither runs it again nor
// loses it.
func TestFinishedToolResultsSurviveRestart(t *testing.T) {
	harness.Spec(t, "HAR-004")

	rt := setupHarnessRuntime(t)
	release := make(chan struct{})
	var fast, slow atomic.Int32
	actorID := turnsAgent(t, rt, "keeper", []protocol.AgentToolDef{
		{Name: "fast", Description: "Fast", Schema: map[string]any{"type": "object"}},
		{Name: "slow", Description: "Slow", Schema: map[string]any{"type": "object"}},
	}, func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		if name == "fast" {
			fast.Add(1)
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"fast-result"`)}
		}
		slow.Add(1)
		<-release
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"slow-result"`)}
	})

	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "c_fast", Name: "fast", Arguments: json.RawMessage(`{}`)},
		protocol.ToolCall{ID: "c_slow", Name: "slow", Arguments: json.RawMessage(`{}`)})
	rt.EnqueueFakeReply("fake", "Both done.")
	sendGo(t, rt, actorID, `{}`)

	// While the slow one runs, the fast one's result is kept.
	deadline := time.Now().Add(5 * time.Second)
	var kept string
	for time.Now().Before(deadline) && kept == "" {
		for _, pc := range rt.PendingToolCalls(t, actorID) {
			if pc.CallID == "c_fast" && len(pc.ResultJSON) > 0 {
				kept = string(pc.ResultJSON)
			}
			if pc.CallID == "c_slow" && len(pc.ResultJSON) > 0 {
				t.Fatalf("the slow call has a result before it ended")
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(kept, "fast-result") {
		t.Fatalf("expected the fast call's result to be kept while the slow one ran, got %q", kept)
	}
	close(release)
	rt.WaitActorIdle(t, actorID)
	if len(rt.PendingToolCalls(t, actorID)) != 0 {
		t.Fatalf("expected no calls owed once the step ended")
	}

	// After a restart, a call that had ended is answered with its result, though it is not
	// retry-safe; one that had not is cut off.
	rt.SeedPendingCrash(t, actorID, []harness.PendingCrashCall{
		{CallID: "r_fast", ToolName: "fast", ArgsJSON: json.RawMessage(`{}`),
			Result: json.RawMessage(`{"toolCallId":"r_fast","toolName":"fast","text":"kept-before-restart","isError":false}`)},
		{CallID: "r_slow", ToolName: "slow", ArgsJSON: json.RawMessage(`{}`)},
	})
	rt.EnqueueFakeReply("fake", "Resumed.")
	rt.RecoverActor(t, actorID)
	if fast.Load() != 1 || slow.Load() != 1 {
		t.Fatalf("expected no call made again, got fast=%d slow=%d", fast.Load(), slow.Load())
	}
	var sawKept, sawCutOff bool
	for _, m := range messagesOf(t, rt, actorID) {
		data := string(m.Data)
		if m.Role == "tool" && strings.Contains(data, "r_fast") {
			sawKept = strings.Contains(data, "kept-before-restart")
		}
		if m.Role == "tool" && strings.Contains(data, "r_slow") {
			sawCutOff = strings.Contains(data, "cut off")
		}
	}
	if !sawKept || !sawCutOff {
		t.Fatalf("expected the ended call's kept result and the other's cut-off, got kept=%v cutOff=%v", sawKept, sawCutOff)
	}
}

// A person's message moves a task the call waits for to the background, once it has run for the
// floor; a notice does not.
func TestPersonsMessageMovesTaskToBackground(t *testing.T) {
	harness.Spec(t, "HAR-020")

	rt := harness.StartWithOptions(t, harness.RuntimeOptions{TaskFloor: 300 * time.Millisecond})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", nil)
	actorID := turnsAgent(t, rt, "steered", []protocol.AgentToolDef{
		{Name: "noop", Description: "Nothing", Schema: map[string]any{"type": "object"}, Codemode: true},
	}, nil)

	// A task waited for, and one in the background whose end is a notice.
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "c_code", Name: "code", Arguments: json.RawMessage(`{"wait": 60, "code": "await sleep(4); return 'slept'"}`)},
		protocol.ToolCall{ID: "c_quick", Name: "code", Arguments: json.RawMessage(`{"wait": 0, "code": "return 'quick'"}`)})
	rt.EnqueueFakeReply("fake", "Read the new message.")
	rt.EnqueueFakeReply("fake", "Saw the task end.")
	sendGo(t, rt, actorID, `{"ask":"first"}`)

	// The one waited for runs, past the floor, and the other's notice has come.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var tasks protocol.TaskListResponse
		rt.GetJSON(t, "/v1/actors/"+actorID+"/tasks", &tasks)
		running, ended := 0, 0
		for _, tk := range tasks.Items {
			if tk.Status == protocol.TaskRunning {
				running++
			} else {
				ended++
			}
		}
		if running == 1 && ended == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tasks did not start and end as expected: %+v", tasks.Items)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(700 * time.Millisecond)
	for _, m := range messagesOf(t, rt, actorID) {
		if m.Role == "tool" && strings.Contains(string(m.Data), "c_code") {
			t.Fatalf("a notice moved the task to the background: %s", m.Data)
		}
	}
	sent := time.Now()
	sendGo(t, rt, actorID, `{"ask":"steering-message"}`)

	var result string
	for time.Now().Before(sent.Add(3 * time.Second)) {
		for _, m := range messagesOf(t, rt, actorID) {
			if m.Role == "tool" && strings.Contains(string(m.Data), "c_code") {
				result = string(m.Data)
			}
		}
		if result != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(result, "Moved to the background after") || !strings.Contains(result, "for a new message") {
		t.Fatalf("expected the task moved to the background for the message well before it ended, got %q", result)
	}
	// The model is then sent the message.
	deadline = time.Now().Add(5 * time.Second)
	for {
		reqs := rt.FakeProviderRequests("fake")
		if len(reqs) >= 2 && strings.Contains(sentText(reqs[1]), "steering-message") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the model was not sent the message that moved the task")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// And told once the task ends.
	deadline = time.Now().Add(10 * time.Second)
	for {
		var notice bool
		for _, m := range messagesOf(t, rt, actorID) {
			if m.Role == "notice" && strings.Contains(string(m.Data), "slept") {
				notice = true
			}
		}
		if notice {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no notice of the task's end")
		}
		time.Sleep(50 * time.Millisecond)
	}
	rt.WaitActorIdle(t, actorID)
}

// spawn_agent checks its call, gives its child its parent's machine, and finds the child it
// made when it is made again.
func TestSpawnAgentChecksItsCall(t *testing.T) {
	harness.Spec(t, "ACT-004")
	harness.Spec(t, "HAR-007")

	rt := setupHarnessRuntime(t)
	parentDef := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Machine:      true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "parent"},
		Inputs:       []protocol.AgentInputDef{{Type: "go", Schema: map[string]any{"type": "object"}}},
		Subagents: []protocol.AgentSubagentDef{
			{Alias: "worker", Agent: "worker", Description: "Works", Creates: true},
			{Alias: "builder", Agent: "builder", Description: "Builds on a machine", Creates: true},
			{Alias: "strict", Agent: "strict", Description: "Configured", Creates: true},
			{Alias: "ghost", Agent: "ghost", Description: "Never deployed", Creates: true},
			{Alias: "bare", Agent: "worker", Description: "Given no model", Creates: true},
		},
	}
	childDef := func(text string, machine bool, configured bool) protocol.AgentDefinition {
		def := protocol.AgentDefinition{
			Providers:    []protocol.AgentProviderDef{{ID: "fake-alt"}, {ID: "openai"}},
			Machine:      machine,
			Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: text},
		}
		if configured {
			def.Configuration = &protocol.AgentConfigurationDef{Schema: map[string]any{"type": "object"}}
		}
		return def
	}
	rt.RegisterScriptedBundle("// parent", parentDef, nil, func(alias string, params json.RawMessage) protocol.CallOutcome {
		var options struct{ Model *protocol.ActorModel }
		if json.Unmarshal(params, &options) == nil && options.Model != nil {
			return protocol.CallOutcome{OK: true, Value: params}
		}
		switch alias {
		case "strict":
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{"model":{"provider":"fake-alt","id":"fake-alt-default"},"configuration":{"level":"bad"}}`)}
		case "bare":
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{}`)}
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{"model":{"provider":"fake-alt","id":"fake-alt-default"}}`)}
	}, nil)
	rt.RegisterScriptedBundle("// worker", childDef("worker", false, false), nil, nil, nil)
	rt.RegisterScriptedBundle("// builder", childDef("builder", true, false), nil, nil, nil)
	rt.RegisterScriptedBundle("// strict", childDef("strict", false, true), nil, nil, func(json.RawMessage) protocol.CallOutcome {
		return protocol.CallOutcome{OK: false, Kind: "invalid", Issues: []protocol.CallIssue{{Message: "level is low or high"}}}
	})
	for _, name := range []string{"parent", "worker", "builder", "strict"} {
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
			Agent: name, Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// " + name,
		}, "", nil)
	}
	var box protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "box", Agents: protocol.AllAgents()}, "", &box)
	newParent := func() string {
		var created protocol.CreateActorResponse
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/parent/actors", protocol.CreateActorRequest{
			Model:   protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
			Machine: &protocol.CreateActorMachine{ID: "box", Cwd: "/work", Env: map[string]string{"TOKEN": "t-1"}},
		}, "", &created)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create parent: %d", resp.StatusCode)
		}
		return created.Actor.ID
	}
	parentID := newParent()

	calls := []struct {
		id, args, want string
	}{
		{"x1", `{"agent":"worker","name":"a","extra":1}`, "extra is not known"},
		{"x2", `{"agent":"nope","name":"a"}`, "There is no agent nope for you to create one of. There are: worker, builder, strict, ghost, bare"},
		{"x3", `{"agent":"worker","name":"parent"}`, "parent is what a subagent calls you"},
		{"x4", `{"agent":"worker","name":"no spaces"}`, "name is 1 to 64 letters"},
		{"x5", `{"agent":"worker","name":"a","params":5}`, "params is an object"},
		{"x6", `{"agent":"ghost","name":"g"}`, "The agent ghost is not deployed, so none can be created"},
		{"x7", `{"agent":"strict","name":"s"}`, "strict could not be created: its configuration is not valid"},
		{"x7b", `{"agent":"bare","name":"n"}`, "bare could not be created: subagent.create has to give it a model, with provider and id"},
		{"x7c", `{"agent":"worker","name":"old","params":{"model":{"provider":"openai","id":"gpt-6.2-astra"}}}`, `"gpt-6.2-astra" is not one of openai's models`},
		{"x8", `{"agent":"worker","name":"a"}`, "Created a, one of worker"},
		{"x9", `{"agent":"worker","name":"a"}`, "You have a subagent a already. Send it a message with message_agent."},
		{"x10", `{"agent":"builder","name":"b"}`, "Created b, one of builder"},
	}
	var toolCalls []protocol.ToolCall
	for _, c := range calls {
		toolCalls = append(toolCalls, protocol.ToolCall{ID: c.id, Name: "spawn_agent", Arguments: json.RawMessage(c.args)})
	}
	rt.EnqueueFakeReply("fake", "", toolCalls...)
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "m1", Name: "message_agent", Arguments: json.RawMessage(`{"to":"a","message":"hello a"}`)})
	rt.EnqueueFakeReply("fake", "Spawned.")
	sendGo(t, rt, parentID, `{}`)
	rt.WaitActorIdle(t, parentID)

	results := map[string]string{}
	for _, m := range messagesOf(t, rt, parentID) {
		var tr struct {
			ToolCallID string `json:"toolCallId"`
			Text       string `json:"text"`
		}
		if m.Role == "tool" && json.Unmarshal(m.Data, &tr) == nil {
			results[tr.ToolCallID] = tr.Text
		}
	}
	for _, c := range calls {
		if !strings.Contains(results[c.id], c.want) {
			t.Fatalf("call %s %s: expected %q, got %q", c.id, c.args, c.want, results[c.id])
		}
	}

	var subs protocol.ActorListResponse
	rt.GetJSON(t, "/v1/actors/"+parentID+"/subagents", &subs)
	if len(subs.Items) != 2 {
		t.Fatalf("expected two subagents, got %d", len(subs.Items))
	}
	var childA, childB protocol.Actor
	for _, s := range subs.Items {
		if s.Parent == nil {
			t.Fatalf("a subagent with no parent: %+v", s)
		}
		switch s.Parent.Name {
		case "a":
			childA = s
		case "b":
			childB = s
		}
		if s.Name != nil {
			t.Fatalf("a subagent was given an actor's name: %q", *s.Name)
		}
	}
	if childA.Machine != nil {
		t.Fatalf("a child whose agent has no machine was given one: %+v", childA.Machine)
	}
	if childB.Machine == nil || childB.Machine.ID != box.Machine.ID || childB.Machine.Cwd != "/work" || len(childB.Machine.Env) != 1 || childB.Machine.Env[0] != "TOKEN" {
		t.Fatalf("expected the machine child to work where its parent does, with its environment, got %+v", childB.Machine)
	}

	// Made again after a restart, the calls find what they did: the child, and the message.
	rt.SeedPendingCrash(t, parentID, []harness.PendingCrashCall{
		{CallID: "x8", ToolName: "spawn_agent", ArgsJSON: json.RawMessage(`{"agent":"worker","name":"a"}`)},
		{CallID: "m1", ToolName: "message_agent", ArgsJSON: json.RawMessage(`{"to":"a","message":"hello a"}`)},
	})
	rt.EnqueueFakeReply("fake", "Resumed.")
	rt.RecoverActor(t, parentID)
	rt.GetJSON(t, "/v1/actors/"+parentID+"/subagents", &subs)
	if len(subs.Items) != 2 {
		t.Fatalf("the spawn made again made another child: %d", len(subs.Items))
	}
	var remade string
	for _, m := range messagesOf(t, rt, parentID) {
		if m.Role == "tool" && strings.Contains(string(m.Data), `"x8"`) {
			remade = string(m.Data)
		}
	}
	if !strings.Contains(remade, "Created a, one of worker ("+childA.ID+")") {
		t.Fatalf("expected the spawn made again to find its child, got %s", remade)
	}
	var inputs protocol.InputListResponse
	rt.GetJSON(t, "/v1/actors/"+childA.ID+"/inputs", &inputs)
	said := 0
	for _, in := range inputs.Items {
		if strings.Contains(string(in.Payload), "hello a") {
			said++
		}
	}
	if said != 1 {
		t.Fatalf("expected the message made again to be sent once, got %d", said)
	}

	// Another parent's subagent may have the same name.
	otherID := newParent()
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "y1", Name: "spawn_agent", Arguments: json.RawMessage(`{"agent":"worker","name":"a"}`)})
	rt.EnqueueFakeReply("fake", "Spawned too.")
	sendGo(t, rt, otherID, `{}`)
	rt.WaitActorIdle(t, otherID)
	rt.GetJSON(t, "/v1/actors/"+otherID+"/subagents", &subs)
	if len(subs.Items) != 1 {
		t.Fatalf("expected another parent's subagent named a, got %d: %s", len(subs.Items), marshalToString(messagesOf(t, rt, otherID)))
	}
}

// An agent that searches the web has a search to use, its provider's or the server's.
func TestWebSearchAgentNeedsASearch(t *testing.T) {
	harness.Spec(t, "ACT-016")

	rt := setupHarnessRuntime(t)
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		WebSearch:    true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "searcher"},
	}
	rt.RegisterScriptedBundle("// searcher", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "searcher", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// searcher",
	}, "", nil)
	create := func() (*http.Response, protocol.ErrorEnvelope) {
		var env protocol.ErrorEnvelope
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/searcher/actors", protocol.CreateActorRequest{
			Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		}, "", &env)
		return resp, env
	}
	if resp, env := create(); resp.StatusCode != http.StatusServiceUnavailable || env.Error.Code != protocol.ErrUnavailable {
		t.Fatalf("expected 503 unavailable with no search, got %d %+v", resp.StatusCode, env)
	}
	rt.SetEnv("ACENTRIC_SEARCH_PROVIDER", "exa")
	rt.SetEnv("ACENTRIC_SEARCH_API_KEY", "env-key")
	if resp, env := create(); resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 with the server's search, got %d %+v", resp.StatusCode, env)
	}
}

// A search key the provider refuses is not kept.
func TestSearchKeyIsTriedBeforeItIsKept(t *testing.T) {
	harness.Spec(t, "SRV-036")

	rt := setupHarnessRuntime(t)
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/settings/search", protocol.UpdateSearchSettingsRequest{
		Provider: "tavily", APIKey: harness.RejectedSearchKey,
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest || !strings.Contains(env.Error.Message, "refused the API key") {
		t.Fatalf("expected 400 invalid_request for a refused key, got %d %+v", resp.StatusCode, env)
	}
	var settings protocol.SearchSettings
	rt.GetJSON(t, "/v1/settings/search", &settings)
	if settings.Source != "none" {
		t.Fatalf("a refused key was kept: %+v", settings)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/settings/search", protocol.UpdateSearchSettingsRequest{
		Provider: "tavily", APIKey: "good-key",
	}, "", &settings)
	if resp.StatusCode != http.StatusOK || settings.Source != "api" {
		t.Fatalf("expected a good key to be kept, got %d %+v", resp.StatusCode, settings)
	}
	if q := rt.RecordedSearchQueries(); len(q) != 1 || q[0] != "tavily:good-key:acentric" {
		t.Fatalf("expected the key to be tried with one search, got %v", q)
	}
}
