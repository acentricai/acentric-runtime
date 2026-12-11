package conformance_test

// Claude on a Claude plan, on a stand-in of the Claude Agent SDK run by the provider's own host:
// a session for each conversation, the engine's tools handed over and their results handed
// back, sessions stopped and resumed where the engine's conversation is, and how failures read.

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

var claudeLookup = protocol.AgentToolDef{
	Name:        "lookup_order",
	Description: "Finds an order.",
	Schema:      map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}, "required": []any{"id"}},
}

// claudeEnv is a runtime with Claude, an account signed in to it, and an agent that has a tool.
type claudeEnv struct {
	rt      *harness.Runtime
	fake    *harness.FakeClaude
	dataDir string
	dbPath  string
	blobDir string
	account protocol.Account
	tool    func(args json.RawMessage) protocol.CallOutcome
}

type claudeSetup struct {
	idle        time.Duration
	maxSessions int
	webSearch   bool
	providers   []protocol.AgentProviderDef
	// after is a server before this one: a restart, on its data.
	after *claudeEnv
	tool  func(args json.RawMessage) protocol.CallOutcome
}

func startClaude(t *testing.T, s claudeSetup) *claudeEnv {
	t.Helper()
	env := &claudeEnv{}
	if s.after != nil {
		env.fake, env.dataDir, env.dbPath, env.blobDir = s.after.fake, s.after.dataDir, s.after.dbPath, s.after.blobDir
	} else {
		env.fake = harness.NewFakeClaude(t)
		env.dataDir = filepath.Join(t.TempDir(), "data")
		env.dbPath = filepath.Join(t.TempDir(), "engine.db")
		env.blobDir = filepath.Join(t.TempDir(), "blobs")
	}
	opts := env.fake.Options(env.dataDir)
	opts.IdleAfter = s.idle
	if opts.IdleAfter == 0 {
		opts.IdleAfter = time.Minute
	}
	opts.MaxSessions = s.maxSessions
	if opts.MaxSessions == 0 {
		opts.MaxSessions = 4
	}
	env.rt = harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: env.dbPath, BlobDir: env.blobDir, Claude: opts})
	rt := env.rt
	env.tool = s.tool
	providers := s.providers
	if providers == nil {
		providers = []protocol.AgentProviderDef{{ID: "claude"}}
	}
	def := protocol.AgentDefinition{
		Providers:    providers,
		WebSearch:    s.webSearch,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Be brief."},
		Tools:        []protocol.AgentToolDef{claudeLookup},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// claude", def, func(name string, args json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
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
		Agent: "cl", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// claude",
	}, "", nil)
	env.account = env.signIn(t)
	return env
}

func (env *claudeEnv) signIn(t *testing.T) protocol.Account {
	t.Helper()
	rt := env.rt
	var si protocol.SignIn
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Provider: "claude", Name: "claude-max"}, "", &si); resp.StatusCode != http.StatusCreated {
		t.Fatalf("start claude sign-in: %d", resp.StatusCode)
	}
	var acc protocol.Account
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{Code: "good-code"}, "", &acc); resp.StatusCode != http.StatusOK {
		t.Fatalf("complete claude sign-in: %d", resp.StatusCode)
	}
	return acc
}

// home is the folder of the account's Claude Code.
func (env *claudeEnv) home(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(env.dataDir, "claude", "accounts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one account folder, got %d (%v)", len(entries), err)
	}
	return filepath.Join(env.dataDir, "claude", "accounts", entries[0].Name())
}

func (env *claudeEnv) actor(t *testing.T, provider, model string) string {
	t.Helper()
	var created protocol.CreateActorResponse
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/agents/cl/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: provider, ID: model, Reasoning: protocol.ReasoningHigh},
	}, "", &created); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create actor: %d", resp.StatusCode)
	}
	return created.Actor.ID
}

// say sends the actor a message, and waits for its turn to end.
func (env *claudeEnv) say(t *testing.T, actorID, text string) protocol.Actor {
	t.Helper()
	env.send(t, actorID, text)
	env.rt.WaitActorIdle(t, actorID)
	var actor protocol.Actor
	env.rt.GetJSON(t, "/v1/actors/"+actorID, &actor)
	return actor
}

func (env *claudeEnv) send(t *testing.T, actorID, text string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"text": text})
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{Type: "msg", Payload: payload}, "", nil); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send input: %d", resp.StatusCode)
	}
}

// answers are the actor's stored answers, in order.
func (env *claudeEnv) answers(t *testing.T, actorID string) []protocol.AssistantMessage {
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

func textOfAnswer(am protocol.AssistantMessage) string {
	var b strings.Builder
	for _, block := range am.Content {
		if s, ok := block["text"].(string); ok {
			b.WriteString(s)
		}
	}
	return b.String()
}

func ended(t *testing.T, actor protocol.Actor, want string) {
	t.Helper()
	if actor.LastTurn == nil || actor.LastTurn.End != want {
		t.Fatalf("expected the turn to end %q, got %+v", want, actor.LastTurn)
	}
}

func TestClaudePlanFirstCallInASessionOfItsOwn(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-of-the-host")
	t.Setenv("TZ", "UTC")
	env := startClaude(t, claudeSetup{})
	env.fake.Script(t, harness.ClaudeText("Hello there."))
	actorID := env.actor(t, "claude", "claude-sonnet-5-5")
	ended(t, env.say(t, actorID, "Hi"), "ok")

	answers := env.answers(t, actorID)
	if len(answers) != 1 || textOfAnswer(answers[0]) != "Hello there." {
		t.Fatalf("expected the scripted answer, got %+v", answers)
	}
	am := answers[0]
	if am.Provider != "claude" || am.Format != "anthropic-messages" || am.Model != "claude-sonnet-5-5" || am.ID == "" {
		t.Fatalf("unexpected answer: %+v", am)
	}
	// What the call took in (10 + 90 + 5) and gave out (7).
	if am.Tokens != 112 {
		t.Fatalf("expected the answer's size 112, got %d", am.Tokens)
	}
	// Priced as the same call through the API: Sonnet 5.5's $2 a million in, $0.10 read from the
	// cache, $2.50 written to it for five minutes, and $10 out.
	var usage protocol.UsageReport
	env.rt.GetJSON(t, "/v1/usage", &usage)
	if usage.Totals.Cost == nil || math.Abs(*usage.Totals.Cost-0.0001115) > 1e-12 {
		t.Fatalf("expected the call priced at $0.0001115, got %v", usage.Totals.Cost)
	}

	sessions := env.fake.Sessions(t)
	if len(sessions) != 1 {
		t.Fatalf("expected one session, got %d", len(sessions))
	}
	o := sessions[0].Options
	if o["model"] != "claude-sonnet-5-5" || o["effort"] != "high" {
		t.Fatalf("unexpected model or effort: %v %v", o["model"], o["effort"])
	}
	prompt, _ := o["systemPrompt"].(map[string]any)
	if prompt["type"] != "custom" || prompt["snapshot"] != false || !strings.Contains(prompt["prompt"].(string), "Be brief.") ||
		!strings.Contains(prompt["prompt"].(string), "\n\n# What Claude Code adds\n\n") {
		t.Fatalf("unexpected system prompt: %v", prompt)
	}
	// None of Claude Code's own tools, its settings or its files.
	for name, want := range map[string]any{
		"tools":                  []any{},
		"settingSources":         []any{},
		"permissionMode":         "dontAsk",
		"permissionPrompts":      "none",
		"strictMcpConfig":        true,
		"mcpServersDelivery":     "initialize",
		"includePartialMessages": true,
		"verbatimPrompts":        true,
		"sessionStoreFlush":      "eager",
		"thinking":               map[string]any{"type": "adaptive", "display": "summarized"},
		"title":                  actorID,
	} {
		if !reflect.DeepEqual(o[name], want) {
			t.Fatalf("option %s: expected %v, got %v", name, want, o[name])
		}
	}
	// Each of the engine's tools, by its own name and as the server's: no other.
	allowed, _ := o["allowedTools"].([]any)
	if len(allowed) < 2 || allowed[0] != "lookup_order" || allowed[1] != "mcp__engine__lookup_order" {
		t.Fatalf("unexpected allowedTools: %v", allowed)
	}
	for i := 0; i+1 < len(allowed); i += 2 {
		if allowed[i+1] != "mcp__engine__"+allowed[i].(string) {
			t.Fatalf("unexpected allowedTools: %v", allowed)
		}
	}
	settings, _ := o["settings"].(map[string]any)
	if settings["autoCompactEnabled"] != true || settings["autoCompactWindow"] == nil {
		t.Fatalf("expected Claude Code to compact at the step's size, got %v", settings)
	}
	if o["sessionId"] == nil || o["resume"] != nil {
		t.Fatalf("expected a new session, got sessionId=%v resume=%v", o["sessionId"], o["resume"])
	}
	if !reflect.DeepEqual(sessions[0].MCPServers, []string{"engine"}) {
		t.Fatalf("expected the engine's tool server, got %v", sessions[0].MCPServers)
	}
	// The engine's tools, with their own schemas.
	wantTool := map[string]any{
		"name":        "lookup_order",
		"description": "Finds an order.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}, "required": []any{"id"}},
		"annotations": map[string]any{"readOnlyHint": true},
		"_meta":       map[string]any{"anthropic/alwaysLoad": true, "anthropic/maxResultSizeChars": float64(2_000_000)},
	}
	listed, _ := sessions[0].Listed["tools"].([]any)
	if len(listed) != len(allowed)/2 || !reflect.DeepEqual(listed[0], wantTool) {
		t.Fatalf("unexpected tools/list: %v", sessions[0].Listed)
	}
	// The account's own Claude Code, and nothing of the host's: no key of Anthropic's.
	envOf, _ := o["env"].(map[string]any)
	home := env.home(t)
	if envOf["HOME"] != home || envOf["CLAUDE_CONFIG_DIR"] != home || envOf["CLAUDE_SECURESTORAGE_CONFIG_DIR"] != home || envOf["TZ"] != "UTC" {
		t.Fatalf("unexpected Claude Code environment: %v", envOf)
	}
	if _, ok := envOf["ANTHROPIC_API_KEY"]; ok {
		t.Fatalf("the host's Anthropic key reached Claude Code")
	}
	for name, want := range map[string]string{
		"CLAUDE_AGENT_SDK_MCP_NO_PREFIX": "1", "CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1", "CLAUDE_CODE_DISABLE_CLAUDE_MDS": "1",
		"DISABLE_AUTOUPDATER": "1", "MAX_MCP_OUTPUT_TOKENS": "500000", "CLAUDE_CODE_SILENT_TURN_REMINDER": "0", "CLAUDE_AGENT_SDK_CLIENT_APP": "acentric",
	} {
		if envOf[name] != want {
			t.Fatalf("expected %s=%s in Claude Code's environment, got %v", name, want, envOf[name])
		}
	}
	// The session it is is kept in the actor's log, with its transcript.
	sid := o["sessionId"].(string)
	if kept := env.rt.SessionLog(t, actorID, "session"); len(kept) != 1 || kept[0]["sessionId"] != sid {
		t.Fatalf("expected the session named in the log, got %v", kept)
	}
	if transcript := env.rt.SessionLog(t, actorID, "transcript/"+sid+"/"); len(transcript) != 2 || transcript[1]["uuid"] != am.ID {
		t.Fatalf("expected the transcript in the log, ending at the answer, got %v", transcript)
	}
}

func (env *claudeEnv) update(t *testing.T, actorID string, model protocol.UpdateActorModel) {
	t.Helper()
	var body json.RawMessage
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPatch, "/v1/actors/"+actorID, map[string]any{"model": model}, "", &body); resp.StatusCode != http.StatusOK {
		t.Fatalf("update actor: %d %s", resp.StatusCode, body)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestClaudePlanToolCallsAndTheirResults(t *testing.T) {
	env := startClaude(t, claudeSetup{})
	env.fake.Script(t, harness.ClaudeCall("t1", "lookup_order", map[string]any{"id": 7}), harness.ClaudeText("It shipped."))
	actorID := env.actor(t, "claude", "claude-opus-5-5")
	ended(t, env.say(t, actorID, "Where is order 7?"), "ok")

	answers := env.answers(t, actorID)
	if len(answers) != 2 || answers[0].Content[0]["type"] != "tool_use" || answers[0].Content[0]["name"] != "lookup_order" || textOfAnswer(answers[1]) != "It shipped." {
		t.Fatalf("unexpected answers: %+v", answers)
	}
	// One session, which got the engine's result as its call's.
	sessions := env.fake.Sessions(t)
	if len(sessions) != 1 || len(sessions[0].Results) != 1 || sessions[0].Results[0].ID != "t1" {
		t.Fatalf("expected one session with the call's result, got %+v", sessions)
	}
	content, _ := sessions[0].Results[0].Result["content"].([]any)
	if len(content) != 1 || !strings.Contains(content[0].(map[string]any)["text"].(string), "Order 7: shipped.") {
		t.Fatalf("unexpected result: %v", sessions[0].Results[0].Result)
	}
}

func TestClaudePlanMessageWhileToolsRunIsHeardAfterTheirResults(t *testing.T) {
	release := make(chan struct{})
	running := make(chan struct{}, 1)
	env := startClaude(t, claudeSetup{tool: func(json.RawMessage) protocol.CallOutcome {
		running <- struct{}{}
		<-release
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"Order 7: shipped."`)}
	}})
	env.fake.Script(t, harness.ClaudeCall("t1", "lookup_order", map[string]any{"id": 7}), harness.ClaudeText("It shipped."), harness.ClaudeText("Yes."))
	actorID := env.actor(t, "claude", "claude-opus-5-5")
	env.send(t, actorID, "Where is order 7?")
	<-running
	env.send(t, actorID, "And quickly?")
	close(release)
	env.rt.WaitActorIdle(t, actorID)
	waitFor(t, "the message to be heard", func() bool {
		s := env.fake.Sessions(t)
		return len(s) == 1 && len(s[0].Heard) == 2
	})
	heard := env.fake.Sessions(t)[0].Heard
	if heard[1]["priority"] != "next" || !strings.Contains(env.fake.Sessions(t)[0].HeardText()[1], "And quickly?") {
		t.Fatalf("expected the message sent with priority next, got %v", heard[1])
	}
	if heard[0]["priority"] != nil {
		t.Fatalf("the first message is not sent while tools run: %v", heard[0])
	}
}

func TestClaudePlanResumesAfterARestartFromTheLog(t *testing.T) {
	before := startClaude(t, claudeSetup{})
	before.fake.Script(t, harness.ClaudeCall("t1", "lookup_order", map[string]any{"id": 7}), harness.ClaudeText("It shipped."))
	actorID := before.actor(t, "claude", "claude-opus-5-5")
	ended(t, before.say(t, actorID, "Where is order 7?"), "ok")
	last := before.answers(t, actorID)[1]
	before.rt.CloseProviders()

	// A server started again: the same folder and database, and no session running.
	after := startClaude(t, claudeSetup{after: before})
	after.fake.Script(t, harness.ClaudeText("On Tuesday."))
	ended(t, after.say(t, actorID, "When?"), "ok")
	if got := after.answers(t, actorID); len(got) != 3 || textOfAnswer(got[2]) != "On Tuesday." {
		t.Fatalf("unexpected answers: %+v", got)
	}
	sessions := after.fake.Sessions(t)
	if len(sessions) != 2 {
		t.Fatalf("expected a second session, got %d", len(sessions))
	}
	first, resumed := sessions[0], sessions[1]
	if resumed.Options["resume"] != first.Options["sessionId"] || resumed.Options["sessionId"] != nil {
		t.Fatalf("expected the session resumed, got resume=%v sessionId=%v", resumed.Options["resume"], resumed.Options["sessionId"])
	}
	// Put back to the last answer the engine has, and told only what is new.
	if n := len(resumed.ResumedWith); n == 0 || resumed.ResumedWith[n-1]["uuid"] != last.ID {
		t.Fatalf("expected the transcript to end at the last answer %s, got %v", last.ID, resumed.ResumedWith)
	}
	if heard := resumed.HeardText(); len(heard) != 1 || !strings.Contains(heard[0], "When?") {
		t.Fatalf("expected only the new message heard, got %v", heard)
	}
}

func TestClaudePlanResumesFromClaudeCodesFileWhenTheLogLacksTheAnswer(t *testing.T) {
	before := startClaude(t, claudeSetup{})
	before.fake.Script(t, harness.ClaudeText("Hello."))
	actorID := before.actor(t, "claude", "claude-opus-5-5")
	ended(t, before.say(t, actorID, "Hi"), "ok")
	answer := before.answers(t, actorID)[0]
	before.rt.CloseProviders()
	sid := before.fake.Sessions(t)[0].Options["sessionId"].(string)
	stream := "transcript/" + sid + "/"
	full := before.rt.SessionLog(t, actorID, stream)

	// Claude Code writes its own file before it tells the log: after a sudden stop, the file has
	// the answer the log was not told of.
	before.rt.ReplaceSessionLog(t, actorID, stream, full[:1])
	dir := filepath.Join(before.home(t), "projects", "project")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, entry := range full {
		raw, _ := json.Marshal(entry)
		lines = append(lines, string(raw))
	}
	if err := os.WriteFile(filepath.Join(dir, sid+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	after := startClaude(t, claudeSetup{after: before})
	after.fake.Script(t, harness.ClaudeText("Hello again."))
	ended(t, after.say(t, actorID, "Hi again"), "ok")
	resumed := after.fake.Sessions(t)[1]
	if n := len(resumed.ResumedWith); n != 2 || resumed.ResumedWith[n-1]["uuid"] != answer.ID {
		t.Fatalf("expected the transcript from Claude Code's file, got %v", resumed.ResumedWith)
	}
	// The log has it again.
	if kept := after.rt.SessionLog(t, actorID, stream); len(kept) < 2 || kept[1]["uuid"] != answer.ID {
		t.Fatalf("expected the log put back from the file, got %v", kept)
	}
}

func TestClaudePlanStartsAgainOnTheSameTranscriptWhenWhatItWasStartedWithChanges(t *testing.T) {
	env := startClaude(t, claudeSetup{})
	env.fake.Script(t, harness.ClaudeText("Hello."), harness.ClaudeText("Hello again."))
	actorID := env.actor(t, "claude", "claude-opus-5-5")
	ended(t, env.say(t, actorID, "Hi"), "ok")
	first := env.answers(t, actorID)[0]
	low := protocol.ReasoningLow
	env.update(t, actorID, protocol.UpdateActorModel{Reasoning: &low})
	ended(t, env.say(t, actorID, "Hi again"), "ok")

	sessions := env.fake.Sessions(t)
	if len(sessions) != 2 || !sessions[0].Stopped {
		t.Fatalf("expected the first session stopped and a second started, got %+v", sessions)
	}
	resumed := sessions[1]
	if resumed.Options["resume"] != sessions[0].Options["sessionId"] || resumed.Options["effort"] != "low" {
		t.Fatalf("expected the session resumed at the new effort, got %v %v", resumed.Options["resume"], resumed.Options["effort"])
	}
	if n := len(resumed.ResumedWith); n == 0 || resumed.ResumedWith[n-1]["uuid"] != first.ID {
		t.Fatalf("expected the transcript put back to the answer, got %v", resumed.ResumedWith)
	}
	if heard := resumed.HeardText(); len(heard) != 1 || !strings.Contains(heard[0], "Hi again") {
		t.Fatalf("expected only what is new heard, got %v", heard)
	}
}

func TestClaudePlanWritesTheResultsAStoppedSessionWaitedForIntoItsTranscript(t *testing.T) {
	// The session has nothing to do while the tool runs, longer than it is kept.
	env := startClaude(t, claudeSetup{idle: 50 * time.Millisecond, tool: func(json.RawMessage) protocol.CallOutcome {
		time.Sleep(400 * time.Millisecond)
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"Order 7: shipped."`)}
	}})
	env.fake.Script(t, harness.ClaudeCall("t1", "lookup_order", map[string]any{"id": 7}), harness.ClaudeText("It shipped."))
	actorID := env.actor(t, "claude", "claude-opus-5-5")
	ended(t, env.say(t, actorID, "Where is order 7?"), "ok")
	first := env.answers(t, actorID)[0]

	sessions := env.fake.Sessions(t)
	if len(sessions) != 2 || !sessions[0].Stopped {
		t.Fatalf("expected the idle session stopped and resumed, got %+v", sessions)
	}
	resumed := sessions[1]
	written := resumed.ResumedWith[len(resumed.ResumedWith)-1]
	msg, _ := written["message"].(map[string]any)
	content, _ := msg["content"].([]any)
	if written["type"] != "user" || written["parentUuid"] != first.ID || written["sourceToolAssistantUUID"] != first.ID || len(content) != 1 {
		t.Fatalf("expected the result written after the answer, got %v", written)
	}
	block := content[0].(map[string]any)
	inner, _ := block["content"].([]any)
	if block["type"] != "tool_result" || block["tool_use_id"] != "t1" || len(inner) != 1 || !strings.Contains(inner[0].(map[string]any)["text"].(string), "Order 7: shipped.") {
		t.Fatalf("unexpected result block: %v", block)
	}
	if heard := resumed.HeardText(); len(heard) != 1 || heard[0] != "The results of your tool calls are above: go on." {
		t.Fatalf("expected the session told to go on, got %v", heard)
	}
}

func TestClaudePlanStopsAnIdleSessionAndResumesItAtTheNextCall(t *testing.T) {
	env := startClaude(t, claudeSetup{idle: 50 * time.Millisecond})
	env.fake.Script(t, harness.ClaudeText("One."), harness.ClaudeText("Two."))
	actorID := env.actor(t, "claude", "claude-opus-5-5")
	ended(t, env.say(t, actorID, "Hi"), "ok")
	waitFor(t, "the idle session to stop", func() bool { return env.fake.Sessions(t)[0].Stopped })
	ended(t, env.say(t, actorID, "Again"), "ok")
	sessions := env.fake.Sessions(t)
	if len(sessions) != 2 || sessions[1].Options["resume"] != sessions[0].Options["sessionId"] {
		t.Fatalf("expected the session resumed, got %+v", sessions)
	}
}

func TestClaudePlanKeepsOnlySoManySessions(t *testing.T) {
	env := startClaude(t, claudeSetup{maxSessions: 1})
	env.fake.Script(t, harness.ClaudeText("A."), harness.ClaudeText("B."))
	one := env.actor(t, "claude", "claude-opus-5-5")
	two := env.actor(t, "claude", "claude-opus-5-5")
	ended(t, env.say(t, one, "Hi"), "ok")
	ended(t, env.say(t, two, "Hi"), "ok")
	sessions := env.fake.Sessions(t)
	if len(sessions) != 2 || !sessions[0].Stopped || sessions[1].Stopped {
		t.Fatalf("expected the session that waited longest stopped, got %+v", sessions)
	}
}

func TestClaudePlanHandoffFromAnotherProviderAndBack(t *testing.T) {
	env := startClaude(t, claudeSetup{providers: []protocol.AgentProviderDef{{ID: "fake"}, {ID: "claude"}}})
	env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{Provider: "fake", Name: "fake-default", APIKey: "valid-key"}, "", nil)
	actorID := env.actor(t, "fake", "fake-default")
	env.rt.EnqueueFakeReply("fake", "Earlier reply.")
	ended(t, env.say(t, actorID, "Hi"), "ok")

	claude, model := "claude", "claude-opus-5-5"
	env.update(t, actorID, protocol.UpdateActorModel{Provider: &claude, ID: &model})
	env.fake.Script(t, harness.ClaudeText("Got it, continuing."))
	ended(t, env.say(t, actorID, "Again"), "ok")
	sessions := env.fake.Sessions(t)
	if len(sessions) != 1 || sessions[0].Options["resume"] != nil {
		t.Fatalf("expected a fresh session, got %+v", sessions)
	}
	heard := strings.Join(sessions[0].HeardText(), "\n")
	for _, want := range []string{"<conversation-history>", "[User]: ", "Hi", "[Assistant]: Earlier reply.", "Again"} {
		if !strings.Contains(heard, want) {
			t.Fatalf("expected %q in what the session heard, got %q", want, heard)
		}
	}

	// Away to another provider, and back: the session it was in is stopped and forgotten.
	fakeID, fakeModel := "fake", "fake-default"
	env.update(t, actorID, protocol.UpdateActorModel{Provider: &fakeID, ID: &fakeModel})
	waitFor(t, "the session to stop", func() bool { return env.fake.Sessions(t)[0].Stopped })
	if streams := env.rt.SessionLogStreams(t, actorID); len(streams) != 0 {
		t.Fatalf("expected the session log cleared, got %v", streams)
	}
	env.rt.EnqueueFakeReply("fake", "Back on fake.")
	ended(t, env.say(t, actorID, "Still there?"), "ok")
	env.update(t, actorID, protocol.UpdateActorModel{Provider: &claude, ID: &model})
	env.fake.Script(t, harness.ClaudeText("Back on Claude."))
	ended(t, env.say(t, actorID, "And now?"), "ok")
	sessions = env.fake.Sessions(t)
	if len(sessions) != 2 || sessions[1].Options["resume"] != nil || sessions[1].Options["sessionId"] == sessions[0].Options["sessionId"] {
		t.Fatalf("expected a new session, not the one before, got %+v", sessions)
	}
}

func TestClaudePlanDeletingAnActorStopsItsSession(t *testing.T) {
	env := startClaude(t, claudeSetup{})
	env.fake.Script(t, harness.ClaudeText("Hi."))
	actorID := env.actor(t, "claude", "claude-opus-5-5")
	ended(t, env.say(t, actorID, "Hi"), "ok")
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodDelete, "/v1/actors/"+actorID+"?force=true", nil, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete actor: %d", resp.StatusCode)
	}
	waitFor(t, "the session to stop", func() bool { return env.fake.Sessions(t)[0].Stopped })
}

func TestClaudePlanSearchOfClaudeCodesOwnGoesOnWithoutTheEngine(t *testing.T) {
	harness.Spec(t, "HAR-028")
	env := startClaude(t, claudeSetup{webSearch: true})
	env.fake.Script(t,
		map[string]any{"content": []map[string]any{{"type": "tool_use", "id": "s1", "name": "WebSearch", "input": map[string]any{"query": "node"}}}, "stop": "tool_use"},
		harness.ClaudeText("Node 26."),
	)
	actorID := env.actor(t, "claude", "claude-opus-5-5")
	ended(t, env.say(t, actorID, "Search"), "ok")
	answers := env.answers(t, actorID)
	if len(answers) != 2 || textOfAnswer(answers[1]) != "Node 26." {
		t.Fatalf("expected the turn to go on to the answer after the search, got %+v", answers)
	}
	want := map[string]any{"type": "server_tool_use", "id": "s1", "name": "web_search", "input": map[string]any{"query": "node"}}
	if !reflect.DeepEqual(answers[0].Content[0], want) {
		t.Fatalf("expected the search kept as the server's, got %v", answers[0].Content[0])
	}
	o := env.fake.Sessions(t)[0].Options
	allowed, _ := o["allowedTools"].([]any)
	if !reflect.DeepEqual(o["tools"], []any{"WebSearch"}) || allowed[len(allowed)-1] != "WebSearch" {
		t.Fatalf("expected Claude Code's search, and only it, got tools=%v allowed=%v", o["tools"], allowed)
	}
}

func TestClaudePlanFailedCalls(t *testing.T) {
	harness.Spec(t, "HAR-028")
	t.Run("signed out", func(t *testing.T) {
		env := startClaude(t, claudeSetup{})
		if err := os.Remove(filepath.Join(env.home(t), "signed-in")); err != nil {
			t.Fatal(err)
		}
		env.fake.Script(t, map[string]any{"fail": "Not logged in · Please run /login"})
		actorID := env.actor(t, "claude", "claude-opus-5-5")
		actor := env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		if !strings.Contains(actor.LastTurn.Reason, "Claude Code is not signed in") {
			t.Fatalf("expected the turn to read as signed out, got %q", actor.LastTurn.Reason)
		}
		var acc protocol.Account
		env.rt.GetJSON(t, "/v1/accounts/"+env.account.ID, &acc)
		if acc.SignIn == nil || !strings.Contains(acc.SignIn.SignedOut, "not signed in") {
			t.Fatalf("expected the account marked signed out, got %+v", acc.SignIn)
		}
	})
	t.Run("refused though signed in", func(t *testing.T) {
		env := startClaude(t, claudeSetup{})
		env.fake.Script(t, map[string]any{"fail": "OAuth token has expired"}, harness.ClaudeText("Hello."))
		actorID := env.actor(t, "claude", "claude-opus-5-5")
		ended(t, env.say(t, actorID, "Hi"), "ok")
		if got := env.answers(t, actorID); len(got) != 1 || textOfAnswer(got[0]) != "Hello." {
			t.Fatalf("expected the call made again in a new session, got %+v", got)
		}
		if n := len(env.fake.Sessions(t)); n != 2 {
			t.Fatalf("expected the failed session not gone on with, got %d sessions", n)
		}
	})
	t.Run("rate limited until the plan's limit lifts", func(t *testing.T) {
		env := startClaude(t, claudeSetup{})
		env.fake.Script(t, map[string]any{"fail": "Claude usage limit reached", "limited": true, "resetsIn": 0.6}, harness.ClaudeText("Hello."))
		actorID := env.actor(t, "claude", "claude-opus-5-5")
		start := time.Now()
		ended(t, env.say(t, actorID, "Hi"), "ok")
		if waited := time.Since(start); waited < 400*time.Millisecond {
			t.Fatalf("expected the call made again once the limit lifted, it was made after %v", waited)
		}
	})
	t.Run("A failure is read by its code", func(t *testing.T) {
		env := startClaude(t, claudeSetup{})
		env.fake.Script(t, map[string]any{"fail": "API Error: 400", "error": "billing_error"})
		actorID := env.actor(t, "claude", "claude-opus-5-5")
		actor := env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		if !strings.Contains(actor.LastTurn.Reason, "billing_error") || env.fake.ScriptLeft(t) != 0 || len(env.fake.Sessions(t)) != 1 {
			t.Fatalf("expected a billing error not tried again, got %q", actor.LastTurn.Reason)
		}

		// Signed out, said with a code and no word of it in the text.
		env = startClaude(t, claudeSetup{})
		if err := os.Remove(filepath.Join(env.home(t), "signed-in")); err != nil {
			t.Fatal(err)
		}
		env.fake.Script(t, map[string]any{"fail": "API Error: 401", "error": "authentication_failed"})
		actorID = env.actor(t, "claude", "claude-opus-5-5")
		actor = env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		var acc protocol.Account
		env.rt.GetJSON(t, "/v1/accounts/"+env.account.ID, &acc)
		if !strings.Contains(actor.LastTurn.Reason, "Claude Code is not signed in") || acc.SignIn == nil || acc.SignIn.SignedOut == "" {
			t.Fatalf("expected the account signed out by its code, got %q, %+v", actor.LastTurn.Reason, acc.SignIn)
		}

		env = startClaude(t, claudeSetup{})
		env.fake.Script(t, map[string]any{"fail": "API Error: 400", "terminal": "prompt_too_long"})
		actorID = env.actor(t, "claude", "claude-opus-5-5")
		actor = env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		if env.fake.ScriptLeft(t) != 0 || len(env.fake.Sessions(t)) != 1 {
			t.Fatalf("expected a prompt too long by its terminal reason not tried again, got %q", actor.LastTurn.Reason)
		}
	})
	t.Run("A used-up plan says which limit, and whether it needs credits", func(t *testing.T) {
		env := startClaude(t, claudeSetup{})
		env.fake.Script(t, map[string]any{"fail": "You're out of extra usage", "limited": true, "resetsIn": 3600, "limitType": "seven_day", "errorCode": "credits_required"})
		actorID := env.actor(t, "claude", "claude-opus-5-5")
		start := time.Now()
		actor := env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		if !strings.Contains(actor.LastTurn.Reason, "weekly limit") || !strings.Contains(actor.LastTurn.Reason, "credits") {
			t.Fatalf("expected the weekly limit and credits named, got %q", actor.LastTurn.Reason)
		}
		if waited := time.Since(start); waited > 30*time.Second {
			t.Fatalf("expected no wait for a limit only credits lift, waited %v", waited)
		}
	})
	t.Run("prompt too long", func(t *testing.T) {
		env := startClaude(t, claudeSetup{})
		env.fake.Script(t, map[string]any{"fail": "Prompt is too long"})
		actorID := env.actor(t, "claude", "claude-opus-5-5")
		actor := env.say(t, actorID, "Hi")
		ended(t, actor, "failed")
		if !strings.Contains(actor.LastTurn.Reason, "Prompt is too long") || env.fake.ScriptLeft(t) != 0 {
			t.Fatalf("expected the turn to fail as too long, got %q", actor.LastTurn.Reason)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		env := startClaude(t, claudeSetup{})
		env.fake.Script(t, map[string]any{"hang": true})
		actorID := env.actor(t, "claude", "claude-opus-5-5")
		env.send(t, actorID, "Hi")
		waitFor(t, "the call to start", func() bool { return env.fake.ScriptLeft(t) == 0 })
		if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/interrupt", nil, "", nil); resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
			t.Fatalf("interrupt: %d", resp.StatusCode)
		}
		env.rt.WaitActorIdle(t, actorID)
		var actor protocol.Actor
		env.rt.GetJSON(t, "/v1/actors/"+actorID, &actor)
		ended(t, actor, "interrupted")
		waitFor(t, "the session to stop", func() bool { return env.fake.Sessions(t)[0].Stopped })
	})
}

func TestClaudePlanInstallsTheSDKFromItsLockfile(t *testing.T) {
	fake := harness.NewFakeClaude(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	opts := *fake.Options(dataDir)
	npmLog := filepath.Join(fake.Dir, "npm.log")

	// Installed the first time, from the shipped lockfile, with no package's scripts run.
	sdkDir, _, ver, ran, err := harness.EnsureClaudeSDK(t.Context(), opts)
	if err != nil || !ran || ver != harness.ClaudeSDKVersion() {
		t.Fatalf("first install: err=%v ran=%v ver=%q", err, ran, ver)
	}
	logged, _ := os.ReadFile(npmLog)
	if !strings.Contains(string(logged), "NPM:ci --omit=dev --no-audit --no-fund --ignore-scripts") {
		t.Fatalf("expected npm ci from the lockfile, got %s", logged)
	}
	if lock, _ := os.ReadFile(filepath.Join(sdkDir, "package-lock.json")); string(lock) != string(harness.ClaudeShippedLock()) {
		t.Fatalf("expected the shipped lockfile in the SDK's folder")
	}
	// Not again while the folder has what this server installs.
	if _, _, _, ran, err := harness.EnsureClaudeSDK(t.Context(), opts); err != nil || ran {
		t.Fatalf("expected the installed SDK used, err=%v ran=%v", err, ran)
	}
	// Installed again when the folder has another lockfile: another server's.
	if err := os.WriteFile(filepath.Join(sdkDir, "package-lock.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ran, err := harness.EnsureClaudeSDK(t.Context(), opts); err != nil || !ran {
		t.Fatalf("expected the SDK installed again for another lockfile, err=%v ran=%v", err, ran)
	}
	// A folder given with ACENTRIC_CLAUDE_SDK is used as it is, without npm.
	other := harness.ClaudeOptions{DataDir: filepath.Join(t.TempDir(), "other"), SDKDirOverride: sdkDir, BinaryOverride: fake.Binary, NPMBinary: "/nonexistent/npm"}
	if _, _, _, ran, err := harness.EnsureClaudeSDK(t.Context(), other); err != nil || ran {
		t.Fatalf("expected ACENTRIC_CLAUDE_SDK used without npm, err=%v ran=%v", err, ran)
	}
	empty := harness.ClaudeOptions{DataDir: filepath.Join(t.TempDir(), "other"), SDKDirOverride: t.TempDir(), BinaryOverride: fake.Binary}
	if _, _, _, _, err := harness.EnsureClaudeSDK(t.Context(), empty); err == nil || !strings.Contains(err.Error(), "ACENTRIC_CLAUDE_SDK") {
		t.Fatalf("expected an ACENTRIC_CLAUDE_SDK with no SDK refused, got %v", err)
	}
}

func TestClaudePlanSignIn(t *testing.T) {
	env := startClaude(t, claudeSetup{})
	rt := env.rt
	accounts := filepath.Join(env.dataDir, "claude", "accounts")
	var p protocol.Provider
	rt.GetJSON(t, "/v1/providers/claude", &p)
	if p.Auth.Flow != protocol.SignInFlowCode || !p.WebSearch {
		t.Fatalf("unexpected claude spec: %+v", p)
	}
	// The account signed in at the start: Claude's own sign-in, in a folder of its own.
	if env.account.Credential != protocol.CredentialLocalSignIn || env.account.SignIn == nil || env.account.SignIn.Email == nil || *env.account.SignIn.Email != "ada@example.test" {
		t.Fatalf("unexpected account: %+v", env.account)
	}
	if !strings.Contains(env.fake.Log(t), "ARGS:auth login --claudeai") {
		t.Fatalf("expected Claude's sign-in asked for, got %s", env.fake.Log(t))
	}
	home := env.home(t)

	start := func(req protocol.StartSignInRequest) protocol.SignIn {
		t.Helper()
		var si protocol.SignIn
		if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", req, "", &si); resp.StatusCode != http.StatusCreated || !strings.HasPrefix(si.URL, "https://claude.ai/oauth/authorize?") {
			t.Fatalf("start sign-in: %d %+v", resp.StatusCode, si)
		}
		return si
	}
	complete := func(id, code string) (int, protocol.Account) {
		t.Helper()
		var acc protocol.Account
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+id+"/complete", protocol.CompleteSignInRequest{Code: code}, "", &acc)
		return resp.StatusCode, acc
	}

	// A code Claude does not take leaves the sign-in waiting for another; so does none.
	si := start(protocol.StartSignInRequest{Provider: "claude", Name: "second"})
	if code, _ := complete(si.ID, "   "); code == http.StatusOK {
		t.Fatalf("expected an empty code refused")
	}
	if code, _ := complete(si.ID, "bad-code"); code != http.StatusBadRequest {
		t.Fatalf("expected a wrong code refused, got %d", code)
	}
	code, second := complete(si.ID, "good-code")
	if code != http.StatusOK || second.Credential != protocol.CredentialLocalSignIn {
		t.Fatalf("expected the sign-in finished with the right code, got %d %+v", code, second)
	}
	if entries, _ := os.ReadDir(accounts); len(entries) != 2 {
		t.Fatalf("expected a folder for each account, got %d", len(entries))
	}

	// A new account's sign-in given up leaves no folder.
	abandoned := start(protocol.StartSignInRequest{Provider: "claude", Name: "third"})
	if resp := rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sign-ins/"+abandoned.ID, nil, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("abandon sign-in: %d", resp.StatusCode)
	}
	waitFor(t, "the abandoned folder to go", func() bool {
		entries, _ := os.ReadDir(accounts)
		return len(entries) == 2
	})

	// Signed in again in the account's own folder, which giving it up leaves.
	again := start(protocol.StartSignInRequest{Account: env.account.ID})
	if resp := rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sign-ins/"+again.ID, nil, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("abandon re-auth: %d", resp.StatusCode)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("expected the account's folder kept, got %v", err)
	}
	again = start(protocol.StartSignInRequest{Account: env.account.ID})
	if code, _ := complete(again.ID, "good-code"); code != http.StatusOK {
		t.Fatalf("complete re-auth: %d", code)
	}
	entries, _ := os.ReadDir(accounts)
	found := false
	for _, e := range entries {
		found = found || filepath.Join(accounts, e.Name()) == home
	}
	if len(entries) != 2 || !found {
		t.Fatalf("expected the re-auth in the same folder, got %v", entries)
	}

	// Deleting an account signs its Claude Code out and removes its folder.
	if resp := rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+env.account.ID, nil, "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete account: %d", resp.StatusCode)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("expected the account's folder removed, got %v", err)
	}
	if !strings.Contains(env.fake.Log(t), "CMD:auth logout") {
		t.Fatalf("expected Claude Code signed out, got %s", env.fake.Log(t))
	}
}

func TestClaudePlanFileDocumentEncoding(t *testing.T) {
	env := startClaude(t, claudeSetup{})
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "claude"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Be brief."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	env.rt.RegisterScriptedBundle("// claude-files", def, nil, nil, nil)
	env.rt.SetInputHandler("// claude-files", func(_ string, payload json.RawMessage) protocol.CallOutcome {
		var p struct {
			Parts json.RawMessage `json:"parts"`
		}
		_ = json.Unmarshal(payload, &p)
		return protocol.CallOutcome{OK: true, Value: p.Parts}
	})
	env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "cl-files", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// claude-files",
	}, "", nil)
	var created protocol.CreateActorResponse
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/agents/cl-files/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "claude", ID: "claude-sonnet-5-5", Reasoning: protocol.ReasoningMedium},
	}, "", &created); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create actor: %d", resp.StatusCode)
	}
	actorID := created.Actor.ID
	env.fake.Script(t, harness.ClaudeText("Read them."))
	txtB64 := base64.StdEncoding.EncodeToString([]byte("plain memo text"))
	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n"))
	rawPayload, _ := json.Marshal(map[string]any{
		"parts": []map[string]any{
			{"type": "text", "text": "Read these files."},
			{"type": "file", "filename": "notes.txt", "source": map[string]any{"type": "base64", "mediaType": "text/plain", "data": txtB64}},
			{"type": "file", "filename": "memo.pdf", "source": map[string]any{"type": "base64", "mediaType": "application/pdf", "data": pdfB64}},
			{"type": "file", "filename": "remote.pdf", "source": map[string]any{"type": "url", "url": "https://example.com/remote.pdf"}},
		},
	})
	if resp := env.rt.DoJSON(t, env.rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: rawPayload,
	}, "", nil); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send input: %d", resp.StatusCode)
	}
	env.rt.WaitActorIdle(t, actorID)
	var actor protocol.Actor
	env.rt.GetJSON(t, "/v1/actors/"+actorID, &actor)
	ended(t, actor, "ok")

	sessions := env.fake.Sessions(t)
	if len(sessions) != 1 || len(sessions[0].Heard) != 1 {
		t.Fatalf("expected 1 session with 1 heard message, got %+v", sessions)
	}
	msgObj, _ := sessions[0].Heard[0]["message"].(map[string]any)
	blocks, _ := msgObj["content"].([]any)
	var sawTextDoc, sawPDFDoc, sawURLDoc bool
	for _, raw := range blocks {
		blk, _ := raw.(map[string]any)
		if blk["type"] != "document" {
			continue
		}
		src, _ := blk["source"].(map[string]any)
		switch blk["title"] {
		case "notes.txt":
			if src["type"] == "text" && src["media_type"] == "text/plain" && src["data"] == "plain memo text" {
				sawTextDoc = true
			}
		case "memo.pdf":
			if src["type"] == "base64" && src["media_type"] == "application/pdf" && src["data"] == pdfB64 {
				sawPDFDoc = true
			}
		case "remote.pdf":
			if src["type"] == "url" && src["url"] == "https://example.com/remote.pdf" {
				sawURLDoc = true
			}
		}
	}
	if !sawTextDoc || !sawPDFDoc || !sawURLDoc {
		t.Fatalf("unexpected document encoding (text=%v pdf=%v url=%v): %v", sawTextDoc, sawPDFDoc, sawURLDoc, blocks)
	}
}
