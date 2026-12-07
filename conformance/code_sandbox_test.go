package conformance_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func codeAgentDef() protocol.AgentDefinition {
	return protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Machine:      false,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "script agent"},
		Tools: []protocol.AgentToolDef{
			{Name: "count", Description: "Counts calls", Schema: map[string]any{"type": "object"}, Codemode: true},
			{Name: "charge", Description: "Charges a card", Schema: map[string]any{"type": "object"}, Codemode: true},
		},
		Inputs: []protocol.AgentInputDef{{Type: "go", Schema: map[string]any{"type": "object"}}},
	}
}

func deployCodeAgent(t *testing.T, rt *harness.Runtime) string {
	t.Helper()
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "script-agent", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.1.0"}, Code: "// script-agent",
	}, "", nil)
	return deployCodeAgentActor(t, rt, "")
}

func deployCodeAgentActor(t *testing.T, rt *harness.Runtime, name string) string {
	t.Helper()
	req := protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}
	if name != "" {
		req.Name = &name
	}
	var res protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/script-agent/actors", req, "", &res)
	return res.Actor.ID
}

// runCode has the model call `code` once with args, and returns the task it made.
func runCode(t *testing.T, rt *harness.Runtime, actorID, taskID string, args map[string]any) protocol.TaskDetail {
	t.Helper()
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "tc_" + taskID, Name: "code", Arguments: mustRawJSON(args)})
	rt.EnqueueFakeReply("fake", "done "+taskID)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)
	var task protocol.TaskDetail
	if resp := rt.GetJSON(t, "/v1/actors/"+actorID+"/tasks/"+taskID, &task); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET task %s: %d", taskID, resp.StatusCode)
	}
	return task
}

func TestCodeSandboxIsolationLimitsAndDeterminism(t *testing.T) {
	harness.Spec(t, "HAR-008")
	harness.Spec(t, "HAR-025")

	rt := setupHarnessRuntime(t)
	var counted atomic.Int32
	rt.RegisterScriptedBundle("// script-agent", codeAgentDef(), func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		counted.Add(1)
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{"n":1}`)}
	}, nil, nil)
	actorID := deployCodeAgent(t, rt)

	// Nothing of the host is reachable, and the clock, the time zone and Math.random are the VM's own.
	s1 := runCode(t, rt, actorID, "s1", map[string]any{"code": `
		let imported;
		try { await import("fs"); imported = "yes"; } catch (e) { imported = e.name; }
		const hostOf = (function () { return this; })();
		const r = Math.random();
		return {
			kinds: [typeof process, typeof require, typeof fetch, typeof setTimeout, typeof WeakRef, typeof FinalizationRegistry, typeof hostOf.process],
			imported,
			now: Date.now(),
			iso: new Date().toISOString(),
			offset: new Date().getTimezoneOffset(),
			local: new Date(2026, 0, 2, 3, 4).toISOString(),
			hours: new Date(Date.UTC(2026, 0, 2, 23)).getHours(),
			randomOK: r >= 0 && r < 1,
			builtinsFrozen: Object.isFrozen(Array.prototype) && Object.isFrozen(JSON),
			allTools: ALL_TOOLS.map((t) => t.name),
			globals: [typeof searchTools, typeof describeTool, typeof sleep, typeof resultOf, typeof logsOf, typeof store.get, typeof text, typeof image, typeof exit],
		};
	`})
	if s1.Status != protocol.TaskDone {
		t.Fatalf("expected s1 done, got %+v", s1)
	}
	var got struct {
		Kinds          []string `json:"kinds"`
		Imported       string   `json:"imported"`
		Now            int64    `json:"now"`
		ISO            string   `json:"iso"`
		Offset         int      `json:"offset"`
		Local          string   `json:"local"`
		Hours          int      `json:"hours"`
		RandomOK       bool     `json:"randomOK"`
		BuiltinsFrozen bool     `json:"builtinsFrozen"`
		AllTools       []string `json:"allTools"`
		Globals        []string `json:"globals"`
	}
	if err := json.Unmarshal(s1.Result, &got); err != nil {
		t.Fatalf("decode s1 result %s: %v", s1.Result, err)
	}
	for i, k := range got.Kinds {
		if k != "undefined" {
			t.Fatalf("host global %d reachable in the sandbox (%s): %+v", i, k, got.Kinds)
		}
	}
	if got.Imported == "yes" {
		t.Fatalf("import must not load modules")
	}
	start := rt.Now()
	if got.Now != start.UnixMilli() || got.ISO != start.UTC().Format("2006-01-02T15:04:05.000Z") {
		t.Fatalf("script clock must start at the script's start time %v, got now=%d iso=%s", start, got.Now, got.ISO)
	}
	if got.Offset != 0 || got.Local != "2026-01-02T03:04:00.000Z" || got.Hours != 23 {
		t.Fatalf("script time must be UTC, got offset=%d local=%s hours=%d", got.Offset, got.Local, got.Hours)
	}
	if !got.RandomOK || !got.BuiltinsFrozen {
		t.Fatalf("unexpected sandbox state: %+v", got)
	}
	if strings.Join(got.AllTools, ",") != "count,charge" {
		t.Fatalf("ALL_TOOLS = %v", got.AllTools)
	}
	for _, g := range got.Globals {
		if g != "function" {
			t.Fatalf("expected every documented global to be a function, got %v", got.Globals)
		}
	}

	// The 64 MiB memory limit fails the script, not the engine: 16 MiB fits, 16 + 2×40 MiB does not.
	// (Whole buffers at once: filling memory piece by piece is slow under -race.)
	s2 := runCode(t, rt, actorID, "s2", map[string]any{"code": `
		const small = new ArrayBuffer(16 << 20);
		text("small fits: " + small.byteLength);
		const a = new ArrayBuffer(40 << 20);
		const b = new ArrayBuffer(40 << 20);
		return a.byteLength + b.byteLength;
	`})
	if s2.Status != protocol.TaskFailed || !strings.Contains(s2.Logs, "small fits: 16777216") || !strings.Contains(s2.Logs, "out of memory") {
		t.Fatalf("expected s2 failed with out of memory, got %+v", s2)
	}

	// A script that never yields is stopped at its timeout.
	began := time.Now()
	s3 := runCode(t, rt, actorID, "s3", map[string]any{"code": `while (true) {}`, "timeout": 1})
	if !strings.Contains(s3.Logs, "[timed out]") || time.Since(began) > 8*time.Second {
		t.Fatalf("expected s3 to time out after ~1s, got %+v after %s", s3, time.Since(began))
	}

	// Waiting on nothing that can resume the script fails it at once.
	s4 := runCode(t, rt, actorID, "s4", map[string]any{"code": `await new Promise(() => {});`})
	if s4.Status != protocol.TaskFailed || !strings.Contains(s4.Logs, "can never settle") {
		t.Fatalf("expected s4 failed as stalled, got %+v", s4)
	}

	// Output helpers, an error's stack, and resultOf/logsOf of an ended script.
	s5 := runCode(t, rt, actorID, "s5", map[string]any{"code": `
		text("hello");
		console.log("logged", { a: 1 });
		const earlier = await resultOf("s1");
		const logs = await logsOf("s2");
		let failed;
		try { await resultOf("s2"); } catch (e) { failed = e.message; }
		return { offset: earlier.offset, logsHaveOOM: logs.includes("out of memory"), failed };
	`})
	var s5got struct {
		Offset      int    `json:"offset"`
		LogsHaveOOM bool   `json:"logsHaveOOM"`
		Failed      string `json:"failed"`
	}
	_ = json.Unmarshal(s5.Result, &s5got)
	if s5.Status != protocol.TaskDone || !s5got.LogsHaveOOM || !strings.Contains(s5got.Failed, "s2 failed") || !strings.Contains(s5.Logs, "hello") || !strings.Contains(s5.Logs, `logged {"a":1}`) {
		t.Fatalf("unexpected s5: %+v (%+v)", s5, s5got)
	}

	// Up to 16 tool calls run at once; all of them are answered.
	s6 := runCode(t, rt, actorID, "s6", map[string]any{"code": `
		const all = await Promise.all(Array.from({ length: 40 }, () => tools.count({})));
		return all.length;
	`})
	if s6.Status != protocol.TaskDone || string(s6.Result) != "40" {
		t.Fatalf("expected s6 to return 40, got %+v", s6)
	}
}

func TestCodeScriptReplaysAfterRestart(t *testing.T) {
	harness.Spec(t, "HAR-026")
	harness.Spec(t, "HAR-018")

	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "acentric.db")
	blobDir := filepath.Join(dataDir, "blobs")
	def := codeAgentDef()

	// --- Engine 1: the script calls count (finishes), then charge (cut off by the stop). ---
	rt1 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir})
	rt1.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", nil)
	var counts1, charges1 atomic.Int32
	charging := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	rt1.RegisterScriptedBundle("// script-agent", def, func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		switch name {
		case "count":
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(fmt.Sprintf(`{"n":%d}`, counts1.Add(1)))}
		case "charge":
			charges1.Add(1)
			charging <- struct{}{}
			<-release
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"charged"`)}
	}, nil, nil)
	actorID := deployCodeAgent(t, rt1)

	script := `
		const first = await tools.count({});
		const r = Math.random();
		const startedAt = Date.now();
		await store.set("r", r);
		let charged;
		try { charged = await tools.charge({ amount: 10 }); } catch (e) { charged = "error: " + e.message; }
		const again = await tools.count({});
		return { first: first.n, again: again.n, r, stored: await store.get("r"), startedAt, charged };
	`
	// wait: 0 detaches the script; the turn ends while it runs.
	rt1.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "tc_s1", Name: "code", Arguments: mustRawJSON(map[string]any{"code": script, "wait": 0})})
	rt1.EnqueueFakeReply("fake", "started")
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt1.WaitActorIdle(t, actorID)
	waitCharging := func() {
		select {
		case <-charging:
		case <-time.After(10 * time.Second):
			t.Fatalf("script never reached charge")
		}
	}
	waitCharging()

	// A second actor's turn waits on its script inline (wait: 30) when the engine stops: the turn
	// still owes the code call.
	inlineID := deployCodeAgentActor(t, rt1, "inline")
	rt1.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "tc_inline", Name: "code", Arguments: mustRawJSON(map[string]any{"code": script, "wait": 30})})
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/actors/"+inlineID+"/inputs", protocol.SendInputRequest{
		Type: "go", Payload: json.RawMessage(`{}`),
	}, "", nil)
	waitCharging()

	// The engine stops while both charges are under way.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_ = rt1.CloseHarness(ctx)
	cancel()
	var mid protocol.TaskDetail
	rt1.GetJSON(t, "/v1/actors/"+actorID+"/tasks/s1", &mid)
	if mid.Status != protocol.TaskRunning || counts1.Load() != 2 || charges1.Load() != 2 {
		t.Fatalf("expected s1 still running after the stop with count=1 charge=1, got %+v count=%d charge=%d", mid, counts1.Load(), charges1.Load())
	}

	// --- Engine 2 on the same data: the script is replayed and goes on. ---
	rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir})
	if resp := rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "strong-password-1",
	}, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("sign in on engine 2: %d", resp.StatusCode)
	}
	var counts2, charges2 atomic.Int32
	rt2.RegisterScriptedBundle("// script-agent", def, func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		switch name {
		case "count":
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(fmt.Sprintf(`{"n":%d}`, 100+counts2.Add(1)))}
		case "charge":
			charges2.Add(1)
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"charged-again"`)}
	}, nil, nil)
	rt2.EnqueueFakeReply("fake", "noted")
	rt2.EnqueueFakeReply("fake", "noted")
	rt2.RecoverAll(t)

	var done protocol.TaskDetail
	deadline := time.Now().Add(10 * time.Second)
	for {
		rt2.GetJSON(t, "/v1/actors/"+actorID+"/tasks/s1", &done)
		if done.Status != protocol.TaskRunning || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rt2.WaitActorIdle(t, actorID)
	if done.Status != protocol.TaskDone {
		t.Fatalf("expected replayed s1 done, got %+v", done)
	}
	var got struct {
		First     int     `json:"first"`
		Again     int     `json:"again"`
		R         float64 `json:"r"`
		Stored    float64 `json:"stored"`
		StartedAt int64   `json:"startedAt"`
		Charged   string  `json:"charged"`
	}
	if err := json.Unmarshal(done.Result, &got); err != nil {
		t.Fatalf("decode result %s: %v", done.Result, err)
	}
	// count was not made again (its first result came from the journal), charge was not retried
	// (not retrySafe), and the script saw the same random number and start time as before.
	rt2.WaitActorIdle(t, inlineID)
	if got.First != 1 || got.Again <= 100 || counts2.Load() != 2 || charges2.Load() != 0 {
		t.Fatalf("expected first=1 (journal) again>100 (new call), count2=2 charge2=0; got %+v count2=%d charge2=%d", got, counts2.Load(), charges2.Load())
	}
	if got.R != got.Stored || got.StartedAt != rt1.Now().UnixMilli() {
		t.Fatalf("replay must see the same random number and clock: %+v", got)
	}
	if !strings.Contains(got.Charged, "The call of charge was cut off when the engine stopped. It may or may not have run.") {
		t.Fatalf("expected charge cut off, got %q", got.Charged)
	}

	// The turn that owed the inline code call is answered with the continued script's result.
	var inlineMsgs protocol.MessageListResponse
	rt2.GetJSON(t, "/v1/actors/"+inlineID+"/messages", &inlineMsgs)
	answered := false
	for _, m := range inlineMsgs.Items {
		if m.Role == "tool" && strings.Contains(string(m.Data), "tc_inline") {
			data := string(m.Data)
			answered = strings.Contains(data, `\"first\": 2`) && strings.Contains(data, "was cut off when the engine stopped")
			if !answered {
				t.Fatalf("unexpected inline code result: %s", data)
			}
		}
	}
	var inline protocol.Actor
	rt2.GetJSON(t, "/v1/actors/"+inlineID, &inline)
	if !answered || inline.LastTurn == nil || inline.LastTurn.End != "ok" {
		t.Fatalf("expected the owed code call answered and the turn ended ok, answered=%v actor=%+v", answered, inline.LastTurn)
	}

	// The detached script delivered its completion notice.
	var msgs protocol.MessageListResponse
	rt2.GetJSON(t, "/v1/actors/"+actorID+"/messages", &msgs)
	saw := false
	for _, m := range msgs.Items {
		if m.Role == "notice" && strings.Contains(string(m.Data), "Background task s1") {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("expected a completion notice for s1")
	}
}
