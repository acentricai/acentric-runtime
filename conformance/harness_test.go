package conformance_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func setupHarnessRuntime(t *testing.T) *harness.Runtime {
	t.Helper()
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Register default accounts for "fake" and "fake-alt" providers.
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake-alt", Name: "fake-alt-default", APIKey: "valid-key",
	}, "", nil)
	return rt
}

func TestTurnLoopAutoUpgradeToolsAndScaffold(t *testing.T) {
	harness.Spec(t, "HAR-001")
	harness.Spec(t, "HAR-002")
	harness.Spec(t, "HAR-006")

	rt := setupHarnessRuntime(t)

	defV1 := protocol.AgentDefinition{
		Providers:     []protocol.AgentProviderDef{{ID: "fake"}, {ID: "fake-alt"}},
		Machine:       false,
		WebSearch:     false,
		MCP:           false,
		Instructions:  protocol.AgentInstructionsDef{Kind: "static", Text: "Agent instructions v1."},
		Configuration: &protocol.AgentConfigurationDef{Schema: map[string]any{"type": "object"}},
		Secrets:       []string{"SHOP_KEY"},
		Tools: []protocol.AgentToolDef{
			{Name: "lookup_order", Description: "Looks up order", Schema: map[string]any{"type": "object"}, RetrySafe: true},
		},
		Inputs: []protocol.AgentInputDef{{Type: "ticket", Schema: map[string]any{"type": "object"}}},
	}
	defV2 := defV1
	defV2.Instructions = protocol.AgentInstructionsDef{Kind: "static", Text: "Agent instructions v2."}

	var toolCalls atomic.Int32
	rt.RegisterScriptedBundle("// v1", defV1, nil, nil, nil)
	rt.RegisterScriptedBundle("// v2", defV2, func(name string, args json.RawMessage, secretFn func(string) (string, bool, error)) protocol.CallOutcome {
		toolCalls.Add(1)
		sec, ok, err := secretFn("SHOP_KEY")
		if err != nil || !ok {
			return protocol.CallOutcome{OK: false, Kind: "error", Error: &protocol.CallError{Name: "SecretNotSet", Message: "missing"}}
		}
		b, _ := json.Marshal("order-ok:" + sec + ":" + string(args))
		return protocol.CallOutcome{OK: true, Value: b}
	}, nil, nil)

	// Deploy v1, set agent secret, create unpinned actor
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "shop", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// v1",
	}, "", nil)
	rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/agents/shop/secrets/SHOP_KEY", protocol.SetSecretRequest{Value: "secret-42"}, "", nil)

	var created protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/shop/actors", protocol.CreateActorRequest{
		Model:         protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		Configuration: map[string]any{"shop": "Acme"},
	}, "", &created)

	// Deploy v2 (becomes active) — unpinned actor should auto-upgrade on wake!
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "shop", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// v2",
	}, "", nil)

	// Script model: turn 1 calls lookup_order, turn 2 answers with final text
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "tc_1", Name: "lookup_order", Arguments: json.RawMessage(`{"id":"99"}`)})
	rt.EnqueueFakeReply("fake", "Order 99 is confirmed.")

	// Send input -> wakes actor automatically!
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "ticket", Payload: json.RawMessage(`{"id":"99"}`),
	}, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on SendInput, got %d", resp.StatusCode)
	}
	rt.WaitActorIdle(t, created.Actor.ID)

	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.Deployment.Version != 2 || actor.Behind != nil {
		t.Fatalf("expected unpinned actor to auto-upgrade to v2, got %+v", actor.Deployment)
	}
	if actor.Status != protocol.ActorIdle || actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected idle + lastTurn.end=ok, got status=%s lastTurn=%+v", actor.Status, actor.LastTurn)
	}
	if toolCalls.Load() != 1 {
		t.Fatalf("expected lookup_order executed once, got %d", toolCalls.Load())
	}

	// Verify minimal conditional scaffold ([HAR-006]): has Base + instructions v2, NO Machine/Subagents/Scripts sections!
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) < 2 {
		t.Fatalf("expected 2 model calls, got %d", len(reqs))
	}
	sp := reqs[0].SystemPrompt
	if !strings.Contains(sp, "# Harness") || !strings.Contains(sp, "Agent instructions v2.") {
		t.Fatalf("scaffold missing base or v2 instructions: %q", sp)
	}
	if strings.Contains(sp, "## Machine") || strings.Contains(sp, "## Subagents") || strings.Contains(sp, "## Scripts") {
		t.Fatalf("scaffold leaked absent capability sections: %q", sp)
	}

	// Deploy v3 with stricter config validation that fails -> unpinned actor records `behind`!
	defV3 := defV2
	rt.RegisterScriptedBundle("// v3", defV3, nil, nil, func(_ json.RawMessage) protocol.CallOutcome {
		return protocol.CallOutcome{OK: false, Kind: "invalid", Issues: []protocol.CallIssue{{Message: "region required in v3"}}}
	})
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "shop", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// v3",
	}, "", nil)
	rt.EnqueueFakeReply("fake", "Still running on v2.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "ticket", Payload: json.RawMessage(`{"id":"100"}`),
	}, "", nil)
	rt.WaitActorIdle(t, created.Actor.ID)

	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.Deployment.Version != 2 || actor.Behind == nil || actor.Behind.Deployment.Version != 3 {
		t.Fatalf("expected actor stayed on v2 with behind=v3, got dep=%+v behind=%+v", actor.Deployment, actor.Behind)
	}
}

func TestRetriesFailedTurnAndCrashRecoveryFaultInjection(t *testing.T) {
	harness.Spec(t, "HAR-003")
	harness.Spec(t, "HAR-004")

	rt := setupHarnessRuntime(t)

	var safeCalls, unsafeCalls atomic.Int32
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "recovery test"},
		Tools: []protocol.AgentToolDef{
			{Name: "read_data", Description: "Retry-safe read", Schema: map[string]any{"type": "object"}, RetrySafe: true},
			{Name: "charge_card", Description: "Non-retry-safe write", Schema: map[string]any{"type": "object"}, RetrySafe: false},
		},
		Inputs: []protocol.AgentInputDef{{Type: "go", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// rec", def, func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		if name == "read_data" {
			safeCalls.Add(1)
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"fresh-data"`)}
		}
		unsafeCalls.Add(1)
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"charged"`)}
	}, nil, nil)

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "rec", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// rec",
	}, "", nil)
	var created protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/rec/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &created)

	// [HAR-003] Retryable rate_limit recovers automatically; non-retryable auth fails turn -> POST /retry succeeds!
	rt.EnqueueFakeError("fake", protocol.FailureRateLimit, true, "rate limited once")
	rt.EnqueueFakeReply("fake", "Recovered after retry!")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt.WaitActorIdle(t, created.Actor.ID)

	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected retryable error to recover cleanly, got %+v", actor.LastTurn)
	}

	// Non-retryable error ends turn failed -> POST /retry recovers it!
	rt.EnqueueFakeError("fake", protocol.FailureAuth, false, "bad key")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt.WaitActorIdle(t, created.Actor.ID)

	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "failed" {
		t.Fatalf("expected failed turn, got %+v", actor.LastTurn)
	}

	rt.EnqueueFakeReply("fake", "Retry succeeded!")
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/retry", nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on POST /retry, got %d", resp.StatusCode)
	}
	rt.WaitActorIdle(t, created.Actor.ID)
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected ok after retry, got %+v", actor.LastTurn)
	}

	// [HAR-004] Fault Injection: simulate crash right after persisting 2 owed calls (one retrySafe, one unsafe)!
	rt.SeedPendingCrash(t, created.Actor.ID, []harness.PendingCrashCall{
		{CallID: "crash_safe", ToolName: "read_data", ArgsJSON: json.RawMessage(`{}`), RetrySafe: true},
		{CallID: "crash_unsafe", ToolName: "charge_card", ArgsJSON: json.RawMessage(`{}`), RetrySafe: false},
	})
	rt.EnqueueFakeReply("fake", "Resumed after crash.")
	rt.RecoverActor(t, created.Actor.ID)

	if safeCalls.Load() != 1 {
		t.Fatalf("expected retrySafe tool re-executed exactly once, got %d", safeCalls.Load())
	}
	if unsafeCalls.Load() != 0 {
		t.Fatalf("CRITICAL INVARIANT VIOLATION: non-retrySafe tool was re-executed %d times!", unsafeCalls.Load())
	}

	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID+"/messages?order=asc", &msgs)
	sawCutOff := false
	for _, m := range msgs.Items {
		if m.Role == "tool" && strings.Contains(string(m.Data), "cut off") && strings.Contains(string(m.Data), "charge_card") {
			sawCutOff = true
		}
	}
	if !sawCutOff {
		t.Fatalf("expected explicit cut-off error tool_result for non-retrySafe charge_card")
	}
}

func TestInterruptAbortAndSubagentTree(t *testing.T) {
	harness.Spec(t, "HAR-005")
	harness.Spec(t, "HAR-007")

	rt := setupHarnessRuntime(t)

	parentDef := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		MCP:          true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "parent"},
		Inputs:       []protocol.AgentInputDef{{Type: "task", Schema: map[string]any{"type": "object"}}},
		Subagents: []protocol.AgentSubagentDef{
			{Alias: "worker", Agent: "worker", Description: "Worker agent", Creates: true},
		},
	}
	childDef := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		MCP:          true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "child worker"},
	}

	rt.RegisterScriptedBundle("// parent", parentDef, nil, func(_ string, _ json.RawMessage) protocol.CallOutcome {
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{"model":{"provider":"fake","id":"fake-default"},"inheritMcps":true}`)}
	}, nil)
	rt.RegisterScriptedBundle("// worker", childDef, nil, nil, nil)

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "worker", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// worker",
	}, "", nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "parent", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// parent",
	}, "", nil)

	var parent protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/parent/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		MCPs: map[string]protocol.UpsertMCPRequest{
			"docs": {URL: "https://mcp.docs.example", Headers: map[string]string{"Authorization": "Bearer topsecret"}},
		},
	}, "", &parent)

	// [HAR-007] Parent calls spawn_agent + message_agent in the SAME answer (tests first:true ordering!),
	// child replies via message_agent(to: "parent"), waking parent with <notice from="w1">!
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "tc_msg", Name: "message_agent", Arguments: json.RawMessage(`{"to":"w1","message":"check docs"}`)},
		protocol.ToolCall{ID: "tc_spawn", Name: "spawn_agent", Arguments: json.RawMessage(`{"agent":"worker","name":"w1"}`)},
	)
	rt.EnqueueFakeReply("fake", "Delegated to w1.")
	// Child turn: tries invalid sibling message, then reports back to parent!
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "tc_sib", Name: "message_agent", Arguments: json.RawMessage(`{"to":"w2","message":"hi sibling"}`)},
		protocol.ToolCall{ID: "tc_up", Name: "message_agent", Arguments: json.RawMessage(`{"to":"parent","message":"docs verified"}`)},
	)
	rt.EnqueueFakeReply("fake", "Child done.")
	// Parent receives child's report notice and finishes:
	rt.EnqueueFakeReply("fake", "Got report from w1.")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parent.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "task", Payload: json.RawMessage(`{"go":true}`),
	}, "", nil)

	// Wait for parent & child to settle
	deadline := time.Now().Add(5 * time.Second)
	var subs protocol.ActorListResponse
	for time.Now().Before(deadline) {
		rt.WaitActorIdle(t, parent.Actor.ID)
		rt.GetJSON(t, "/v1/actors/"+parent.Actor.ID+"/subagents", &subs)
		if len(subs.Items) == 1 {
			rt.WaitActorIdle(t, subs.Items[0].ID)
			rt.WaitActorIdle(t, parent.Actor.ID)
			var pMsgs protocol.MessageListResponse
			rt.GetJSON(t, "/v1/actors/"+parent.Actor.ID+"/messages?order=asc", &pMsgs)
			if strings.Contains(mustMarshal(pMsgs.Items), "docs verified") {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	if len(subs.Items) != 1 || len(subs.Items[0].MCPs) != 1 || subs.Items[0].MCPs[0].Name != "docs" {
		t.Fatalf("expected child subagent inheriting docs MCP, got %+v", subs.Items)
	}
	var cMsgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+subs.Items[0].ID+"/messages?order=asc", &cMsgs)
	if !strings.Contains(mustMarshal(cMsgs.Items), "strict parent") {
		t.Fatalf("expected sibling-to-sibling message rejection on child, got %s", mustMarshal(cMsgs.Items))
	}

	// [HAR-005] Interrupt & Abort active turn
	started := make(chan struct{})
	rt.BlockNextFakeGenerate("fake", started)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parent.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "task", Payload: json.RawMessage(`{"block":1}`),
	}, "", nil)
	<-started

	var interrupted protocol.Actor
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parent.Actor.ID+"/interrupt", nil, "", &interrupted)
	if resp.StatusCode != http.StatusOK || interrupted.LastTurn == nil || interrupted.LastTurn.End != "interrupted" {
		t.Fatalf("expected interrupted turn, got %d %+v", resp.StatusCode, interrupted.LastTurn)
	}

	// Schedule a running task, then Abort -> stops tasks, aborts subagents, marks pending quiet
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{
		ID: "tc_sched", Name: "schedule", Arguments: json.RawMessage(`{"note":"later","in":3600,"label":"hourly check"}`),
	})
	rt.EnqueueFakeReply("fake", "Scheduled.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parent.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "task", Payload: json.RawMessage(`{"sched":true}`),
	}, "", nil)
	rt.WaitActorIdle(t, parent.Actor.ID)

	var abortRes protocol.AbortResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parent.Actor.ID+"/abort", nil, "", &abortRes)
	if resp.StatusCode != http.StatusOK || abortRes.Tasks != 1 || abortRes.Agents != 1 {
		t.Fatalf("expected abort stopping 1 task and 1 child agent, got %d %+v", resp.StatusCode, abortRes)
	}
}

func TestCodeModeScheduleMCPFallbackSearchCompactionAndProjection(t *testing.T) {
	harness.Spec(t, "HAR-008")
	harness.Spec(t, "HAR-009")
	harness.Spec(t, "HAR-010")
	harness.Spec(t, "HAR-011")
	harness.Spec(t, "HAR-012")
	harness.Spec(t, "HAR-013")
	harness.Spec(t, "HAR-014")
	harness.Spec(t, "SRV-013")

	rt := setupHarnessRuntime(t)

	// [SRV-013] Fallback search settings: env fallback -> API override -> delete reverts to env!
	rt.SetEnv("ACENTRIC_SEARCH_PROVIDER", "tavily")
	rt.SetEnv("ACENTRIC_SEARCH_API_KEY", "env-tavily-key")
	var searchCfg protocol.SearchSettings
	rt.GetJSON(t, "/v1/settings/search", &searchCfg)
	if searchCfg.Source != "env" || searchCfg.Provider == nil || *searchCfg.Provider != "tavily" {
		t.Fatalf("expected env search fallback, got %+v", searchCfg)
	}

	resp := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/settings/search", protocol.UpdateSearchSettingsRequest{
		Provider: "exa", APIKey: "api-exa-secret",
	}, "", &searchCfg)
	if resp.StatusCode != http.StatusOK || searchCfg.Source != "api" || *searchCfg.Provider != "exa" {
		t.Fatalf("expected API search override, got %d %+v", resp.StatusCode, searchCfg)
	}

	// Real loopback HTTP MCP server verifying sealed Authorization header!
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mcp-sealed-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"echo","description":"Echoes message","inputSchema":{"type":"object"}}]}}`))
		case "tools/call":
			msg, _ := req.Params["arguments"].(map[string]any)["msg"].(string)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"echoed":"` + msg + `"}}`))
		}
	}))
	defer mcpServer.Close()

	// A recent part kept by a compaction this small leaves the older turns to compact ([HAR-013]).
	keep := 1
	def := protocol.AgentDefinition{
		Providers: []protocol.AgentProviderDef{
			{ID: "fake", Compaction: map[string]protocol.ModelCompaction{"fake-default": {RetainRecentTokens: &keep}}},
			{ID: "fake-alt"},
		},
		Machine:      false,
		WebSearch:    true,
		MCP:          true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "coder agent"},
		Tools: []protocol.AgentToolDef{
			{Name: "get_price", Description: "Gets price", Schema: map[string]any{"type": "object"}, Codemode: true},
		},
		Inputs: []protocol.AgentInputDef{{Type: "go", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// code-agent", def, func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		if name == "get_price" {
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{"usd":42}`)}
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}
	}, nil, nil)

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "code-agent", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// code-agent",
	}, "", nil)

	var actorRes protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/code-agent/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &actorRes)
	actorID := actorRes.Actor.ID

	// Attach MCP live -> appends quiet notice without waking idle actor ([HAR-011])!
	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/actors/"+actorID+"/mcps/demo", protocol.UpsertMCPRequest{
		URL:         mcpServer.URL,
		Description: strPtr("Demo MCP"),
		Headers:     map[string]string{"Authorization": "Bearer mcp-sealed-tok"},
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 attaching MCP, got %d", resp.StatusCode)
	}
	if len(rt.FakeProviderRequests("fake")) != 0 {
		t.Fatalf("attaching MCP must stay quiet and never wake idle actor")
	}

	// [HAR-008], [HAR-011], [HAR-012] Run `code` script calling agent codemode tool + MCP tool + durable store + `web_search`!
	codeScript := `
		const servers = await listServers();
		const found = await searchTools("echo");
		const price = await tools.get_price({});
		const echoed = await tools.mcp__demo__echo({ msg: "hello-mcp" });
		await store.set("lastPrice", price.usd);
		const saved = await store.get("lastPrice");
		console.log("servers=" + servers.length + " found=" + found.length);
		return { saved, echoed: echoed.echoed };
	`
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "tc_code", Name: "code", Arguments: mustRawJSON(map[string]any{"code": codeScript})},
		protocol.ToolCall{ID: "tc_search", Name: "web_search", Arguments: json.RawMessage(`{"query":"acentric runtime"}`)},
	)
	rt.EnqueueFakeReply("fake", "Code and search complete.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	// Verify durable store KV written by code script
	var storeList protocol.StoreListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/store", &storeList)
	if len(storeList.Items) != 1 || storeList.Items[0].Key != "lastPrice" || string(storeList.Items[0].Value) != "42" {
		t.Fatalf("expected store[lastPrice]=42, got %+v", storeList.Items)
	}

	// Verify fallback web_search used API-configured exa key
	queries := rt.RecordedSearchQueries()
	// The key was tried when it was set ([SRV-036]), and then searched with.
	if len(queries) != 2 || queries[0] != "exa:api-exa-secret:acentric" || queries[1] != "exa:api-exa-secret:acentric runtime" {
		t.Fatalf("unexpected fallback search queries: %+v", queries)
	}

	// Verify code task s1 recorded and inspectable via GET /tasks/s1
	var taskDetail protocol.TaskDetail
	resp = rt.GetJSON(t, "/v1/actors/"+actorID+"/tasks/s1", &taskDetail)
	if resp.StatusCode != http.StatusOK || taskDetail.Status != protocol.TaskDone || !strings.Contains(string(taskDetail.Result), "hello-mcp") {
		t.Fatalf("unexpected s1 task detail: %d %+v", resp.StatusCode, taskDetail)
	}

	// [HAR-009] & [HAR-010] Schedule recurring cron `code` check:
	//   run 1: returns null -> stays quiet (ZERO LLM call!)
	//   run 2: returns "ALERT" -> wakes actor with <notice>!
	//   and a failing cron check tolerates 2 errors quietly, stops & wakes on 3rd consecutive error!
	quietThenWakeScript := `
		const n = (await store.get("ticks")) ?? 0;
		await store.set("ticks", n + 1);
		if (n === 0) return null;
		return "ALERT_TRIGGERED";
	`
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "tc_s1", Name: "schedule", Arguments: mustRawJSON(map[string]any{
			"code": quietThenWakeScript, "cron": map[string]any{"expression": "* * * * *", "maxRuns": 5}, "label": "alert check",
		})},
		protocol.ToolCall{ID: "tc_s2", Name: "schedule", Arguments: mustRawJSON(map[string]any{
			"code": `throw new Error("boom");`, "cron": map[string]any{"expression": "* * * * *"}, "label": "flaky check",
		})},
	)
	rt.EnqueueFakeReply("fake", "Schedules created.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	// Discover assigned task IDs by label (parallel tool calls may acquire t1/t2 in either order)
	var taskList protocol.TaskListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/tasks?running=true", &taskList)
	var alertTaskID, flakyTaskID string
	for _, tk := range taskList.Items {
		if tk.Label == "alert check" {
			alertTaskID = tk.ID
		} else if tk.Label == "flaky check" {
			flakyTaskID = tk.ID
		}
	}
	if alertTaskID == "" || flakyTaskID == "" {
		t.Fatalf("expected both scheduled tasks running, got %+v", taskList.Items)
	}

	callsBeforeTicks := len(rt.FakeProviderRequests("fake"))

	// Tick 1 (+1 min): alert check returns null (quiet!), flaky check errors #1 (tolerated quietly!) -> ZERO LLM calls!
	rt.Advance(time.Minute)
	rt.TickSchedules(t)
	rt.WaitActorIdle(t, actorID)
	if len(rt.FakeProviderRequests("fake")) != callsBeforeTicks {
		t.Fatalf("expected tick 1 to stay quiet (0 new LLM calls), got %d", len(rt.FakeProviderRequests("fake"))-callsBeforeTicks)
	}

	// Tick 2 (+1 min): alert check returns "ALERT_TRIGGERED" (wakes!), flaky check errors #2 (still tolerated!)
	rt.EnqueueFakeReply("fake", "Handled alert.")
	rt.Advance(time.Minute)
	rt.TickSchedules(t)
	rt.WaitActorIdle(t, actorID)
	if len(rt.FakeProviderRequests("fake")) != callsBeforeTicks+1 {
		t.Fatalf("expected tick 2 to wake actor once, got %d", len(rt.FakeProviderRequests("fake"))-callsBeforeTicks)
	}

	// Stop alert check via HTTP POST /tasks/{id}/stop
	var stoppedTask protocol.Task
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/tasks/"+alertTaskID+"/stop", nil, "", &stoppedTask)
	if resp.StatusCode != http.StatusOK || stoppedTask.Status != protocol.TaskStopped {
		t.Fatalf("expected %s stopped, got %d %+v", alertTaskID, resp.StatusCode, stoppedTask)
	}

	// Tick 3 (+1 min): flaky check hits 3rd consecutive error -> stops as failed & wakes actor!
	rt.EnqueueFakeReply("fake", "Saw flaky check fail.")
	rt.Advance(time.Minute)
	rt.TickSchedules(t)
	rt.WaitActorIdle(t, actorID)
	var flaky protocol.TaskDetail
	rt.GetJSON(t, "/v1/actors/"+actorID+"/tasks/"+flakyTaskID, &flaky)
	if flaky.Status != protocol.TaskFailed || flaky.ConsecutiveErrors != 3 {
		t.Fatalf("expected %s failed after 3 consecutive errors, got %+v", flakyTaskID, flaky)
	}

	// [HAR-013] Manual compaction -> overlay saved, raw messages preserved, post-compaction <notice> lists MCP & store keys!
	rt.EnqueueFakeReply("fake", "Summary of prior work.")
	var compactRes protocol.CompactResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/compact", nil, "", &compactRes)
	if resp.StatusCode != http.StatusOK || !compactRes.Compacted || compactRes.Compaction == nil {
		t.Fatalf("expected compacted=true, got %d %+v", resp.StatusCode, compactRes)
	}
	var compList protocol.CompactionListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &compList)
	if len(compList.Items) != 1 {
		t.Fatalf("expected 1 compaction record, got %d", len(compList.Items))
	}
	var allMsgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages?order=asc", &allMsgs)
	lastMsg := allMsgs.Items[len(allMsgs.Items)-1]
	if lastMsg.Role != "notice" || !strings.Contains(string(lastMsg.Data), "MCP servers: demo") || !strings.Contains(string(lastMsg.Data), "Store keys:") {
		t.Fatalf("expected post-compaction notice listing MCP & store keys, got %+v", lastMsg)
	}

	// [HAR-014] Switch provider fake -> fake-alt between turns, send input, verify cross-provider projection stripped foreign reasoning!
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+actorID, map[string]any{
		"model": map[string]any{"provider": "fake-alt", "id": "fake-alt-default", "reasoning": "low"},
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 switching provider to fake-alt, got %d", resp.StatusCode)
	}
	// First turn on fake (before switch) or append a foreign assistant entry after compaction so fake-alt must project it!
	rt.AppendActorMessage(t, actorID, "assistant", protocol.AssistantMessage{
		Role:     "assistant",
		Provider: "fake",
		Format:   "fake-v1",
		Model:    "fake-default",
		Content: []map[string]any{
			{"type": "reasoning", "text": "FOREIGN_SECRET_THOUGHT"},
			{"type": "text", "text": "Foreign answer text"},
		},
	})
	rt.EnqueueFakeReply("fake-alt", "Hello from fake-alt!")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{"after_switch":true}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	altReqs := rt.FakeProviderRequests("fake-alt")
	if len(altReqs) != 1 {
		t.Fatalf("expected 1 call on fake-alt, got %d", len(altReqs))
	}
	projectedBlob := mustMarshal(altReqs[0].Messages)
	if !strings.Contains(projectedBlob, "Foreign answer text") {
		t.Fatalf("expected foreign assistant text projected to fake-alt: %s", projectedBlob)
	}
	if strings.Contains(projectedBlob, "FOREIGN_SECRET_THOUGHT") {
		t.Fatalf("foreign reasoning was NOT stripped during cross-provider projection: %s", projectedBlob)
	}

	// DELETE /v1/settings/search reverts cleanly to env fallback!
	if resp := rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/settings/search", nil, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting search settings, got %d", resp.StatusCode)
	}
	rt.GetJSON(t, "/v1/settings/search", &searchCfg)
	if searchCfg.Source != "env" || *searchCfg.Provider != "tavily" {
		t.Fatalf("expected revert to env tavily after delete, got %+v", searchCfg)
	}
}

func TestMCPStreamableHTTPSSEAndSession(t *testing.T) {
	harness.Spec(t, "HAR-010")
	harness.Spec(t, "HAR-011")

	rt := setupHarnessRuntime(t)

	// Strict Streamable HTTP MCP server requiring Accept: json+sse, initialize, Mcp-Session-Id,
	// notifications/initialized, and returning text/event-stream responses.
	const wantSession = "mcp-sess-conformance-1"
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acc := r.Header.Get("Accept")
		if !strings.Contains(acc, "application/json") || !strings.Contains(acc, "text/event-stream") {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sse-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Mcp-Session-Id", wantSession)
			_, _ = w.Write([]byte("event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"protocolVersion\":\"2025-03-26\",\"capabilities\":{\"tools\":{}}}}\r\n\r\n"))
		case "notifications/initialized":
			if r.Header.Get("Mcp-Session-Id") != wantSession {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != wantSession {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"tools\":[{\"name\":\"ping\",\"description\":\"Pings SSE MCP\",\"inputSchema\":{\"type\":\"object\"}}]}}\n\n"))
		case "tools/call":
			if r.Header.Get("Mcp-Session-Id") != wantSession {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":" + string(req.ID) + ",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"sse-pong\"}]}}\n\n"))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer mcpServer.Close()

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		MCP:          true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "sse mcp agent"},
		Inputs:       []protocol.AgentInputDef{{Type: "go", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// sse-mcp-agent", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "sse-mcp-agent", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// sse-mcp-agent",
	}, "", nil)

	var actorRes protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/sse-mcp-agent/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &actorRes)
	actorID := actorRes.Actor.ID

	resp := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/actors/"+actorID+"/mcps/ssemcp", protocol.UpsertMCPRequest{
		URL:     mcpServer.URL,
		Headers: map[string]string{"Authorization": "Bearer sse-tok"},
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("attach sse mcp: %d", resp.StatusCode)
	}

	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{
		ID:        "tc_sse_1",
		Name:      "code",
		Arguments: mustRawJSON(map[string]any{"code": `const found = await searchTools("ping"); const out = await tools.mcp__ssemcp__ping({}); return { count: found.length, out };`}),
	})
	rt.EnqueueFakeReply("fake", "SSE MCP succeeded.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{Type: "go", Payload: json.RawMessage(`{}`)}, "", nil)
	rt.WaitActorIdle(t, actorID)

	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &msgs)
	raw, _ := json.Marshal(msgs.Items)
	if !strings.Contains(string(raw), "sse-pong") {
		t.Fatalf("expected sse-pong from Streamable HTTP SSE MCP, got: %s", string(raw))
	}
}

func mustRawJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func mustMarshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func strPtr(s string) *string { return &s }
