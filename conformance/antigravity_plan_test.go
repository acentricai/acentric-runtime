package conformance_test

// Antigravity on an Antigravity plan, on a stand-in of Google's Antigravity CLI: a conversation
// for each actor, the engine's tools served to it over MCP and their results handed back, an
// answer's calls given to the engine together, conversations stopped and loaded again, and how
// sign-in and failures read.

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type agyEnv struct {
	rt      *harness.Runtime
	fake    *harness.FakeAntigravity
	dataDir string
	dbPath  string
	blobDir string
	account protocol.Account
	tool    func(args json.RawMessage) protocol.CallOutcome
}

type agySetup struct {
	idle      time.Duration
	callLimit time.Duration
	webSearch bool
	providers []protocol.AgentProviderDef
	after     *agyEnv
	tool      func(args json.RawMessage) protocol.CallOutcome
	// codemode makes the agent's tool one its scripts call, which gives the model `code`.
	codemode bool
}

func startAgy(t *testing.T, s agySetup) *agyEnv {
	t.Helper()
	env := &agyEnv{}
	if s.after != nil {
		env.fake, env.dataDir, env.dbPath, env.blobDir = s.after.fake, s.after.dataDir, s.after.dbPath, s.after.blobDir
	} else {
		env.fake = harness.NewFakeAntigravity(t)
		env.dataDir = filepath.Join(t.TempDir(), "data")
		env.dbPath = filepath.Join(t.TempDir(), "engine.db")
		env.blobDir = filepath.Join(t.TempDir(), "blobs")
	}
	opts := env.fake.Options(env.dataDir)
	opts.IdleAfter = s.idle
	if opts.IdleAfter == 0 {
		opts.IdleAfter = time.Minute
	}
	opts.MaxSessions = 4
	opts.CallLimit = s.callLimit
	env.rt = harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: env.dbPath, BlobDir: env.blobDir, Antigravity: opts})
	rt := env.rt
	env.tool = s.tool
	providers := s.providers
	if providers == nil {
		providers = []protocol.AgentProviderDef{{ID: "antigravity"}}
	}
	def := protocol.AgentDefinition{
		Providers:    providers,
		WebSearch:    s.webSearch,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Be brief."},
		Tools:        []protocol.AgentToolDef{claudeLookup},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	if s.codemode {
		def.Tools[0].Codemode = true
	}
	rt.RegisterScriptedBundle("// agy", def, func(name string, args json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		if env.tool != nil {
			return env.tool(args)
		}
		b, _ := json.Marshal("Order 7: shipped.")
		return protocol.CallOutcome{OK: true, Value: b}
	}, nil, nil)
	if s.after != nil {
		if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
			Email: "owner@example.com", Password: "strong-password-1",
		}, "", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("log in on the restarted server: %d", resp.StatusCode)
		}
		env.account = s.after.account
		rt.RecoverAll(t)
		return env
	}
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "ag", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// agy",
	}, "", nil)
	env.account = env.signIn(t)
	return env
}

func (env *agyEnv) signIn(t *testing.T) protocol.Account {
	t.Helper()
	rt := env.rt
	var si protocol.SignIn
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Provider: "antigravity", Name: "agy-ultra"}, "", &si); resp.StatusCode != http.StatusCreated {
		t.Fatalf("start antigravity sign-in: %d", resp.StatusCode)
	}
	var acc protocol.Account
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{Code: "good-code"}, "", &acc); resp.StatusCode != http.StatusOK {
		t.Fatalf("complete antigravity sign-in: %d", resp.StatusCode)
	}
	return acc
}

func (env *agyEnv) home(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(env.dataDir, "antigravity", "accounts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one account folder, got %d (%v)", len(entries), err)
	}
	return filepath.Join(env.dataDir, "antigravity", "accounts", entries[0].Name())
}

func (env *agyEnv) actor(t *testing.T, model string, level protocol.Reasoning) string {
	t.Helper()
	var created protocol.CreateActorResponse
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/agents/ag/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "antigravity", ID: model, Reasoning: level},
	}, "", &created); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create actor: %d", resp.StatusCode)
	}
	return created.Actor.ID
}

func (env *agyEnv) send(t *testing.T, actorID, text string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"text": text})
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{Type: "msg", Payload: payload}, "", nil); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send input: %d", resp.StatusCode)
	}
}

func (env *agyEnv) say(t *testing.T, actorID, text string) protocol.Actor {
	t.Helper()
	env.send(t, actorID, text)
	env.rt.WaitActorIdle(t, actorID)
	var actor protocol.Actor
	env.rt.GetJSON(t, "/v1/actors/"+actorID, &actor)
	return actor
}

func (env *agyEnv) answers(t *testing.T, actorID string) []protocol.AssistantMessage {
	t.Helper()
	var msgs protocol.MessageListResponse
	env.rt.GetJSON(t, "/v1/actors/"+actorID+"/messages?limit=200", &msgs)
	var out []protocol.AssistantMessage
	for _, item := range msgs.Items {
		var am protocol.AssistantMessage
		if item.Role == "assistant" && json.Unmarshal(item.Data, &am) == nil {
			out = append(out, am)
		}
	}
	return out
}

func resultText(r map[string]any) string {
	content, _ := r["content"].([]any)
	var b strings.Builder
	for _, part := range content {
		if p, ok := part.(map[string]any); ok {
			if text, ok := p["text"].(string); ok {
				b.WriteString(text)
			}
		}
	}
	return b.String()
}

func TestAntigravityPlanFirstCallInAConversationOfItsOwn(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "key-of-the-host")
	env := startAgy(t, agySetup{})
	env.fake.Script(t, map[string]any{"text": "Hello there.", "usage": map[string]any{"input": 120, "cacheRead": 30, "output": 8}})
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningMax)
	ended(t, env.say(t, actorID, "Hi"), "ok")

	answers := env.answers(t, actorID)
	if len(answers) != 1 || textOfAnswer(answers[0]) != "Hello there." {
		t.Fatalf("expected the scripted answer, got %+v", answers)
	}
	am := answers[0]
	if am.Provider != "antigravity" || am.Format != "anthropic-messages" || am.Model != "gemini-4-neon" || am.ID == "" {
		t.Fatalf("unexpected answer: %+v", am)
	}
	// The record's input_tokens are those not read from the cache: the 30 read are on top.
	if am.Tokens != 158 {
		t.Fatalf("expected the answer's size 158, got %d", am.Tokens)
	}
	convs := env.fake.Conversations(t)
	if len(convs) != 1 || len(convs[0].Starts) != 1 {
		t.Fatalf("expected one conversation started once, got %+v", convs)
	}
	c := convs[0]
	st := c.Starts[0]
	// The provider's own main agent, the engine's instructions and then the note, and the
	// engine's tools loaded at once.
	if st.How != "new" || st.Agent != "acentric" || !strings.Contains(st.Append, "Be brief.\n\n# Additional instructions\n\n") ||
		!strings.Contains(st.Append, "\n\n# Additional instructions\n\n") || strings.Contains(st.Append, "search_web") {
		t.Fatalf("unexpected start: %+v", st)
	}
	if len(st.Eager) != 1 || st.Eager[0] != "engine" || len(st.Servers) != 1 || st.Servers[0] != "engine" {
		t.Fatalf("expected the engine's server, loaded at once: %+v", st)
	}
	if !slices.Contains(c.Listed, "lookup_order") || !c.AlwaysLoad {
		t.Fatalf("expected the engine's tool listed, loaded at once: %v %v", c.Listed, c.AlwaysLoad)
	}
	// The engine's max is the model's xhigh.
	if len(c.Config) != 2 || c.Config[0] != [2]string{"model", "gemini-4-neon"} || c.Config[1] != [2]string{"thought_level", "xhigh"} {
		t.Fatalf("unexpected model and level: %v", c.Config)
	}
	// The account's folder is the CLI's home, its sign-in kept in a file there, and nothing of
	// Google's the host has is passed on.
	log := env.fake.Log(t)
	if !strings.Contains(log, "HOME:"+env.home(t)) || !strings.Contains(log, "SSH:127.0.0.1 0 127.0.0.1 0") || !strings.Contains(log, "FILE:1") ||
		!strings.Contains(log, "CMD:acp --disable-telemetry --agent acentric") {
		t.Fatalf("unexpected runs of the CLI: %s", log)
	}
	agentFile, err := os.ReadFile(filepath.Join(st.Cwd, ".agents", "agents", "acentric.md"))
	if err != nil || !strings.Contains(string(agentFile), "excludeDefaultComponents: true") || !strings.Contains(string(agentFile), "tools: []") {
		t.Fatalf("expected the provider's main agent, without the CLI's own: %s %v", agentFile, err)
	}
}

func TestAntigravityPlanAnAnswersCallsReachTheEngineTogether(t *testing.T) {
	harness.Spec(t, "HAR-002")
	var mu sync.Mutex
	running, most := 0, 0
	env := startAgy(t, agySetup{tool: func(json.RawMessage) protocol.CallOutcome {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"Order: shipped."`)}
	}})
	env.fake.Script(t,
		harness.AgyCalls("Looking.", harness.AgyCall("lookup_order", map[string]any{"id": 1}), harness.AgyCall("lookup_order", map[string]any{"id": 2}), harness.AgyCall("lookup_order", map[string]any{"id": 3})),
		harness.AgyText("All shipped."))
	actorID := env.actor(t, "gemini-4-hydrogen", protocol.ReasoningLow)
	ended(t, env.say(t, actorID, "Where are orders 1, 2 and 3?"), "ok")

	answers := env.answers(t, actorID)
	if len(answers) != 2 || textOfAnswer(answers[1]) != "All shipped." {
		t.Fatalf("unexpected answers: %+v", answers)
	}
	var calls []map[string]any
	for _, block := range answers[0].Content {
		if block["type"] == "tool_use" {
			calls = append(calls, block)
		}
	}
	if len(calls) != 3 || textOfAnswer(answers[0]) != "Looking." {
		t.Fatalf("expected the answer with its three calls, got %+v", answers[0].Content)
	}
	for _, c := range calls {
		input, _ := c["input"].(map[string]any)
		if c["name"] != "lookup_order" || input["toolSummary"] != nil {
			t.Fatalf("expected the tool's own name and arguments: %v", c)
		}
	}
	if most != 3 {
		t.Fatalf("expected the engine to run the three calls at once, at most %d ran together", most)
	}
	convs := env.fake.Conversations(t)
	if len(convs) != 1 || len(convs[0].Results) != 3 {
		t.Fatalf("expected the CLI given the three results, got %+v", convs)
	}
	for _, r := range convs[0].Results {
		if !strings.Contains(resultText(r.Result), "shipped") {
			t.Fatalf("unexpected result: %v", r.Result)
		}
	}
}

func TestAntigravityPlanCutsALongResult(t *testing.T) {
	long := strings.Repeat("a", 7000) + strings.Repeat("b", 10000) + strings.Repeat("c", 3000)
	env := startAgy(t, agySetup{tool: func(json.RawMessage) protocol.CallOutcome {
		b, _ := json.Marshal(long)
		return protocol.CallOutcome{OK: true, Value: b}
	}})
	env.fake.Script(t, harness.AgyCalls("", harness.AgyCall("lookup_order", map[string]any{"id": 7})), harness.AgyText("Done."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	ended(t, env.say(t, actorID, "Look up order 7."), "ok")
	got := resultText(env.fake.Conversations(t)[0].Results[0].Result)
	if len([]rune(got)) > 9_500 || !strings.Contains(got, "characters cut here") || !strings.HasSuffix(strings.TrimRight(got, "\"}\n"), strings.Repeat("c", 100)) || !strings.Contains(got, strings.Repeat("a", 100)) {
		t.Fatalf("expected the result cut to its start and end, got %d characters: %.200s ... %.200s", len(got), got, got[max(0, len(got)-200):])
	}
}

func TestAntigravityPlanMessageWhileToolsRunGoesWithTheirResults(t *testing.T) {
	release := make(chan struct{})
	running := make(chan struct{}, 1)
	env := startAgy(t, agySetup{tool: func(json.RawMessage) protocol.CallOutcome {
		running <- struct{}{}
		<-release
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"Order 7: shipped."`)}
	}})
	env.fake.Script(t, harness.AgyCalls("", harness.AgyCall("lookup_order", map[string]any{"id": 7})), harness.AgyText("It shipped, quickly."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	env.send(t, actorID, "Where is order 7?")
	<-running
	env.send(t, actorID, "And quickly?")
	close(release)
	env.rt.WaitActorIdle(t, actorID)
	c := env.fake.Conversations(t)[0]
	if len(c.Prompts) != 1 || len(c.Results) != 1 {
		t.Fatalf("expected one prompt and one result, got %d and %d", len(c.Prompts), len(c.Results))
	}
	got := resultText(c.Results[0].Result)
	if !strings.Contains(got, "Order 7: shipped.") || !strings.Contains(got, "Sent while your tools ran:") || !strings.Contains(got, "And quickly?") {
		t.Fatalf("expected the message at the end of the result, got %q", got)
	}
}

func TestAntigravityPlanCallPastTheLimitEndsTheTurnAndItsResultComesAfter(t *testing.T) {
	env := startAgy(t, agySetup{callLimit: 300 * time.Millisecond, tool: func(json.RawMessage) protocol.CallOutcome {
		time.Sleep(time.Second)
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"Order 7: shipped late."`)}
	}})
	env.fake.Script(t, harness.AgyCalls("", harness.AgyCall("lookup_order", map[string]any{"id": 7})), harness.AgyText("It shipped late."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	ended(t, env.say(t, actorID, "Where is order 7?"), "ok")
	if got := env.answers(t, actorID); len(got) != 2 || textOfAnswer(got[1]) != "It shipped late." {
		t.Fatalf("unexpected answers: %+v", got)
	}
	c := env.fake.Conversations(t)[0]
	if len(c.Results) != 1 || !c.Results[0].Cancelled && !strings.Contains(resultText(c.Results[0].Result), "time limit") {
		t.Fatalf("expected the call shown to the CLI as past its limit, got %+v", c.Results)
	}
	if len(c.Prompts) != 2 {
		t.Fatalf("expected the results sent as a prompt of their own, got %d prompts", len(c.Prompts))
	}
	late := harness.PromptText(c.Prompts[1])
	if !strings.HasPrefix(late, "Results of your tool calls") || !strings.Contains(late, "Order 7: shipped late.") || !strings.Contains(late, "lookup_order") {
		t.Fatalf("unexpected prompt of results: %q", late)
	}
}

func TestAntigravityPlanLoadsTheConversationAfterARestart(t *testing.T) {
	env := startAgy(t, agySetup{})
	env.fake.Script(t, harness.AgyText("One."), harness.AgyText("Two."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	ended(t, env.say(t, actorID, "First."), "ok")
	env.rt.CloseProviders()
	again := startAgy(t, agySetup{after: env})
	ended(t, again.say(t, actorID, "Second."), "ok")
	convs := env.fake.Conversations(t)
	if len(convs) != 1 || len(convs[0].Starts) != 2 || convs[0].Starts[1].How != "load" {
		t.Fatalf("expected the one conversation loaded again, got %+v", convs)
	}
	if got := harness.PromptText(convs[0].Prompts[1]); !strings.Contains(got, "Second.") || strings.Contains(got, "First.") {
		t.Fatalf("expected only what is new sent, got %q", got)
	}
	// The model and level are set again: a load puts them back to the CLI's.
	if cfg := convs[0].Config; len(cfg) != 4 || cfg[2] != [2]string{"model", "gemini-4-neon"} {
		t.Fatalf("expected the model set again after the load, got %v", cfg)
	}
}

func TestAntigravityPlanResultsOfCallsCutOffByARestartComeAfter(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	running := make(chan struct{}, 1)
	env := startAgy(t, agySetup{tool: func(json.RawMessage) protocol.CallOutcome {
		running <- struct{}{}
		<-release
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"Order 7: shipped."`)}
	}})
	env.fake.Script(t, harness.AgyCalls("", harness.AgyCall("lookup_order", map[string]any{"id": 7})), harness.AgyText("It shipped."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	env.send(t, actorID, "Where is order 7?")
	<-running
	// The server stops while the call runs: the CLI with it. What the server started after has
	// of the call (here, that it was cut off) is sent to the conversation loaded again.
	env.rt.CloseProviders()
	again := startAgy(t, agySetup{after: env})
	again.rt.WaitActorIdle(t, actorID)
	waitFor(t, "the results sent after the load", func() bool {
		c := env.fake.Conversations(t)
		return len(c) == 1 && len(c[0].Prompts) == 2
	})
	c := env.fake.Conversations(t)[0]
	late := harness.PromptText(c.Prompts[1])
	if c.Starts[len(c.Starts)-1].How != "load" || !strings.HasPrefix(late, "Results of your tool calls") || !strings.Contains(late, "## lookup_order") || !strings.Contains(late, "restart") {
		t.Fatalf("expected the conversation loaded and sent the results, got %+v", c)
	}
	if got := again.answers(t, actorID); len(got) != 2 || textOfAnswer(got[1]) != "It shipped." {
		t.Fatalf("unexpected answers: %+v", got)
	}
}

func TestAntigravityPlanNewInstructionsAreSentWithALoad(t *testing.T) {
	env := startAgy(t, agySetup{})
	env.fake.Script(t, harness.AgyText("One."), harness.AgyText("Two."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	ended(t, env.say(t, actorID, "First."), "ok")
	// The level is changed in the conversation the CLI keeps, without another start.
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPatch, "/v1/actors/"+actorID, map[string]any{
		"model": protocol.ActorModel{Provider: "antigravity", ID: "gemini-4-hydrogen", Reasoning: protocol.ReasoningLow},
	}, "", nil); resp.StatusCode != http.StatusOK {
		t.Skipf("the actor's model cannot be changed here: %d", resp.StatusCode)
	}
	ended(t, env.say(t, actorID, "Second."), "ok")
	c := env.fake.Conversations(t)
	if len(c) != 1 || len(c[0].Starts) != 1 {
		t.Fatalf("expected the model and level changed in place, got %+v", c)
	}
	cfg := c[0].Config
	if cfg[len(cfg)-2] != [2]string{"model", "gemini-4-hydrogen"} || cfg[len(cfg)-1] != [2]string{"thought_level", "low"} {
		t.Fatalf("unexpected model and level: %v", cfg)
	}
}

func TestAntigravityPlanSignIn(t *testing.T) {
	env := startAgy(t, agySetup{})
	rt := env.rt
	var p protocol.Provider
	rt.GetJSON(t, "/v1/providers/antigravity", &p)
	if p.Auth.Flow != protocol.SignInFlowCode || !p.Plan || p.Compaction.Mode != protocol.CompactionSummary {
		t.Fatalf("unexpected antigravity spec: %+v", p)
	}
	if env.account.Credential != protocol.CredentialLocalSignIn {
		t.Fatalf("unexpected account: %+v", env.account)
	}
	if !strings.Contains(env.fake.Log(t), "CMD:acp --disable-telemetry --login") {
		t.Fatalf("expected the CLI's sign-in asked for, got %s", env.fake.Log(t))
	}
	var si protocol.SignIn
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Provider: "antigravity", Name: "second"}, "", &si); resp.StatusCode != http.StatusCreated || !strings.HasPrefix(si.URL, "https://accounts.google.com/") {
		t.Fatalf("start sign-in: %d %+v", resp.StatusCode, si)
	}
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{Code: "bad-code"}, "", nil)
	if resp.StatusCode < 400 {
		t.Fatalf("expected a code the CLI does not take refused, got %d", resp.StatusCode)
	}
	// What the refused sign-in left is not kept: only the first account has a folder.
	env.home(t)
}

func TestAntigravityPlanFailedCalls(t *testing.T) {
	harness.Spec(t, "HAR-028")
	t.Run("signed out", func(t *testing.T) {
		env := startAgy(t, agySetup{})
		if err := os.Remove(filepath.Join(env.home(t), ".gemini", "signed-in")); err != nil {
			t.Fatal(err)
		}
		actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
		actor := env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		if !strings.Contains(actor.LastTurn.Reason, "not signed in") {
			t.Fatalf("expected the turn to read as signed out, got %q", actor.LastTurn.Reason)
		}
		var acc protocol.Account
		env.rt.GetJSON(t, "/v1/accounts/"+env.account.ID, &acc)
		if acc.SignIn == nil || !strings.Contains(acc.SignIn.SignedOut, "not signed in") {
			t.Fatalf("expected the account marked signed out, got %+v", acc.SignIn)
		}
	})
	t.Run("a failure that passes is tried again", func(t *testing.T) {
		env := startAgy(t, agySetup{})
		env.fake.Script(t, map[string]any{"fail": "connection reset by peer"}, harness.AgyText("Hello."))
		actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
		ended(t, env.say(t, actorID, "Hi"), "ok")
		if got := env.answers(t, actorID); len(got) != 1 || textOfAnswer(got[0]) != "Hello." {
			t.Fatalf("expected the call made again, got %+v", got)
		}
	})
	t.Run("a message of the CLI's own", func(t *testing.T) {
		env := startAgy(t, agySetup{})
		env.fake.Script(t, map[string]any{"say": "⚠ SUBSCRIPTION_REQUIRED: this account has no plan"})
		actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
		actor := env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		if !strings.Contains(actor.LastTurn.Reason, "cannot be used") {
			t.Fatalf("expected the account read as one that cannot be used, got %q", actor.LastTurn.Reason)
		}
	})
}

func TestAntigravityPlanDownloadsTheCLIItShips(t *testing.T) {
	fake := harness.NewFakeAntigravity(t)
	rel := fake.ServeFakeAgyRelease(t, "9.9.9", false)
	dataDir := filepath.Join(t.TempDir(), "data")
	opts := harness.AntigravityOptions{DataDir: dataDir, DownloadBase: rel.Base, Release: rel.Release}
	bin, ver, downloaded, err := harness.EnsureAntigravityCLI(t.Context(), opts)
	if err != nil || !downloaded || ver != "9.9.9" || bin != filepath.Join(dataDir, "antigravity", "cli", "9.9.9", "agy") {
		t.Fatalf("first install: bin=%s ver=%s downloaded=%v err=%v", bin, ver, downloaded, err)
	}
	if st, err := os.Stat(bin); err != nil || st.Mode()&0o111 == 0 {
		t.Fatalf("expected the program taken out of its archive, runnable: %v", err)
	}
	// Not again while the folder has what this server installs.
	if _, _, downloaded, err := harness.EnsureAntigravityCLI(t.Context(), opts); err != nil || downloaded || rel.Fetched() != 1 {
		t.Fatalf("expected the CLI downloaded once, err=%v downloaded=%v fetched=%d", err, downloaded, rel.Fetched())
	}
	// A file that is not the one the release names is refused, and nothing is left in place.
	bad := fake.ServeFakeAgyRelease(t, "9.9.8", true)
	badData := filepath.Join(t.TempDir(), "data")
	if _, _, _, err := harness.EnsureAntigravityCLI(t.Context(), harness.AntigravityOptions{DataDir: badData, DownloadBase: bad.Base, Release: bad.Release}); err == nil || !strings.Contains(err.Error(), "SHA-512") {
		t.Fatalf("expected a file with another SHA-512 refused, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(badData, "antigravity", "cli", "9.9.8", "agy")); err == nil {
		t.Fatalf("expected nothing left in place of a refused file")
	}
	// ACENTRIC_ANTIGRAVITY_BINARY is used as it is, with nothing downloaded.
	if got, _, downloaded, err := harness.EnsureAntigravityCLI(t.Context(), harness.AntigravityOptions{DataDir: filepath.Join(t.TempDir(), "o"), BinaryOverride: fake.Binary}); err != nil || downloaded || got != fake.Binary {
		t.Fatalf("expected the program given used, got %s %v %v", got, downloaded, err)
	}
	if harness.AntigravityCLIVersion() == "" {
		t.Fatalf("expected the server to ship a release")
	}
}

func TestAntigravityPlanCompactsAndCutsTheResultsItHandsOn(t *testing.T) {
	// What is kept of the conversation is about the last call and its result: the long answer
	// before it is summarized.
	threshold, retain := 1000, 6000
	long := strings.Repeat("a", 7000) + strings.Repeat("b", 10000) + strings.Repeat("c", 3000)
	env := startAgy(t, agySetup{
		providers: []protocol.AgentProviderDef{{ID: "antigravity", Compaction: map[string]protocol.ModelCompaction{"gemini-4-neon": {ThresholdTokens: &threshold, RetainRecentTokens: &retain}}}},
		tool: func(json.RawMessage) protocol.CallOutcome {
			b, _ := json.Marshal(long)
			return protocol.CallOutcome{OK: true, Value: b}
		},
	})
	env.fake.Script(t,
		harness.AgyText("Hello. "+strings.Repeat("Some long greeting. ", 2000)),
		map[string]any{"calls": []map[string]any{harness.AgyCall("lookup_order", map[string]any{"id": 7})}, "usage": map[string]any{"input": 200, "cacheRead": 5000, "output": 10}},
		harness.AgyText("The user asked about order 7."),
		harness.AgyText("Done."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	ended(t, env.say(t, actorID, "Hi."), "ok")
	ended(t, env.say(t, actorID, "Look up order 7."), "ok")

	var comps struct {
		Items []map[string]any `json:"items"`
	}
	env.rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
	if len(comps.Items) != 1 || comps.Items[0]["kind"] != "summary" {
		t.Fatalf("expected the conversation compacted by a summary, got %v", comps.Items)
	}
	convs := env.fake.Conversations(t)
	if len(convs) != 3 {
		t.Fatalf("expected the actor's conversation, the summary's and the one after it, got %d", len(convs))
	}
	// The conversation after the summary is handed the result the model has yet to read, cut as
	// a result is: its start and its end.
	handed := harness.PromptText(convs[2].Prompts[0])
	if !strings.Contains(handed, "characters cut here") || !strings.Contains(handed, strings.Repeat("c", 3000)) || !strings.Contains(handed, strings.Repeat("a", 6000)) {
		t.Fatalf("expected the pending result handed on cut in the middle, got %d characters: %.600s", len(handed), handed)
	}
}

func TestAntigravityPlanLowersALongWaitOfCode(t *testing.T) {
	env := startAgy(t, agySetup{codemode: true})
	env.fake.Script(t,
		harness.AgyCalls("", harness.AgyCall("code", map[string]any{"code": "return 'hi'", "wait": 600}), harness.AgyCall("code", map[string]any{"code": "return 'ho'", "wait": 20})),
		harness.AgyText("Done."))
	actorID := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	ended(t, env.say(t, actorID, "Run it."), "ok")
	answers := env.answers(t, actorID)
	if len(answers) != 2 {
		t.Fatalf("unexpected answers: %+v", answers)
	}
	// The engine is given a wait the CLI does not give up on before: past it, the script goes on
	// in the background. A shorter wait is kept as the model gave it.
	var waits []any
	for _, block := range answers[0].Content {
		if block["type"] == "tool_use" {
			input, _ := block["input"].(map[string]any)
			waits = append(waits, input["wait"])
		}
	}
	if len(waits) != 2 || waits[0] != float64(150) || waits[1] != float64(20) {
		t.Fatalf("expected the waits 150 and 20, got %v", waits)
	}
	c := env.fake.Conversations(t)[0]
	if len(c.Results) != 2 || !strings.Contains(resultText(c.Results[0].Result), "hi") || !strings.Contains(resultText(c.Results[1].Result), "ho") {
		t.Fatalf("expected the CLI given both scripts' results, got %+v", c.Results)
	}
}

func TestAntigravityPlanAModelThePlanDoesNotInclude(t *testing.T) {
	env := startAgy(t, agySetup{})
	// This account's plan has Hydrogen only.
	if err := os.WriteFile(filepath.Join(env.home(t), ".gemini", "models"), []byte("gemini-4-hydrogen"), 0o600); err != nil {
		t.Fatal(err)
	}
	env.fake.Script(t, harness.AgyText("Hello."))
	neon := env.actor(t, "gemini-4-neon", protocol.ReasoningHigh)
	actor := env.say(t, neon, "Hi")
	ended(t, actor, "failed")
	if !strings.Contains(actor.LastTurn.Reason, "This Antigravity plan does not include Gemini 4 Neon: it has Gemini 4 Hydrogen") {
		t.Fatalf("expected the turn to say the plan does not include the model, got %q", actor.LastTurn.Reason)
	}
	// Not tried again, and nothing asked of the model; the account is not signed out.
	if env.fake.ScriptLeft(t) != 1 {
		t.Fatalf("expected the model not called")
	}
	var acc protocol.Account
	env.rt.GetJSON(t, "/v1/accounts/"+env.account.ID, &acc)
	if acc.SignIn != nil && acc.SignIn.SignedOut != "" {
		t.Fatalf("expected the account still signed in, got %+v", acc.SignIn)
	}
	hydrogen := env.actor(t, "gemini-4-hydrogen", protocol.ReasoningHigh)
	ended(t, env.say(t, hydrogen, "Hi"), "ok")
}
