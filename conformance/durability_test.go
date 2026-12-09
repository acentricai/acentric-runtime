package conformance_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestBootRecoveryAcrossRestartAndDataDirLock(t *testing.T) {
	harness.Spec(t, "HAR-018")

	// 1. Exclusive OS flock on dataDir prevents two servers from corrupting the same SQLite DB.
	lockDir := t.TempDir()
	release1, err := harness.AcquireDataLock(lockDir)
	if err != nil {
		t.Fatalf("first AcquireDataLock failed: %v", err)
	}
	if _, err := harness.AcquireDataLock(lockDir); err == nil {
		t.Fatalf("expected second AcquireDataLock on same dir to fail")
	}
	if err := release1(); err != nil {
		t.Fatalf("release first lock: %v", err)
	}
	release2, err := harness.AcquireDataLock(lockDir)
	if err != nil {
		t.Fatalf("AcquireDataLock after release failed: %v", err)
	}
	_ = release2()

	// 2. Real cross-restart recovery using a file-backed SQLite database and FS blob store.
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "acentric.db")
	blobDir := filepath.Join(dataDir, "blobs")

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Durable recovery agent."},
		Tools: []protocol.AgentToolDef{
			{Name: "safe_read", Description: "Idempotent read", Schema: map[string]any{"type": "object"}, RetrySafe: true},
			{Name: "charge_card", Description: "Non-idempotent write", Schema: map[string]any{"type": "object"}, RetrySafe: false},
		},
		Inputs: []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}

	// --- Boot Process 1: seed unfinished state across 4 actors and "crash" without running turns ---
	rt1 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir})
	rt1.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", nil)
	rt1.RegisterScriptedBundle("// dur-v1", def, nil, nil, nil)
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "dur", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// dur-v1",
	}, "", nil)

	// Pause auto-wake so we simulate exact pre-crash durable states in SQLite.
	rt1.PauseAutoWake()

	createActor := func(rt *harness.Runtime, name string) protocol.Actor {
		var res protocol.CreateActorResponse
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/dur/actors", protocol.CreateActorRequest{
			Name:  &name,
			Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		}, "", &res)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create actor %s: status %d", name, resp.StatusCode)
		}
		return res.Actor
	}

	// (a) Actor with a pending queued mailbox input.
	actorPending := createActor(rt1, "pending-mailbox")
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/actors/"+actorPending.ID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"hello after reboot"}`),
	}, "", nil)

	// (b) Actor stuck in working with 2 owed pending tool calls (1 retrySafe, 1 non-retrySafe).
	actorCrash := createActor(rt1, "owed-tools")
	rt1.AppendActorMessage(t, actorCrash.ID, "user", map[string]any{"text": "run tools"})
	rt1.SeedPendingCrash(t, actorCrash.ID, []harness.PendingCrashCall{
		{CallID: "c_safe", ToolName: "safe_read", ArgsJSON: json.RawMessage(`{"k":"v"}`), RetrySafe: true},
		{CallID: "c_unsafe", ToolName: "charge_card", ArgsJSON: json.RawMessage(`{"amt":10}`), RetrySafe: false},
	})

	// (c) Actor with an orphaned running detached code task ("s1").
	actorOrphan := createActor(rt1, "orphan-task")
	rt1.SeedOrphanedRunningTask(t, actorOrphan.ID, protocol.TaskCode, "s1", "long-job")

	// (d) Actor + child subagent with an unfinished cascading abort marker (actor_stopping).
	actorStopping := createActor(rt1, "stopping-parent")
	childID := rt1.CreateChildActor(t, actorStopping.ID, "worker", actorStopping.Agent, actorStopping.Deployment.ID)
	rt1.SetActorStatus(t, actorStopping.ID, protocol.ActorWorking, nil)
	rt1.SetActorStatus(t, childID, protocol.ActorWorking, nil)
	rt1.SeedStoppingActor(t, actorStopping.ID)

	// --- Boot Process 2 against the SAME SQLite DB & blob dir ---
	rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir})
	// Log in using owner persisted from Process 1!
	loginResp := rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "strong-password-1",
	}, "", nil)
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 login on restarted server, got %d", loginResp.StatusCode)
	}

	var safeExecs, unsafeExecs atomic.Int32
	rt2.RegisterScriptedBundle("// dur-v1", def, func(name string, args json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		switch name {
		case "safe_read":
			safeExecs.Add(1)
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"safe-reexecuted"`)}
		case "charge_card":
			unsafeExecs.Add(1)
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"should-not-run"`)}
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}
	}, nil, nil)

	// Run RecoverAll on boot!
	recovered := rt2.RecoverAll(t)
	if recovered < 3 {
		t.Fatalf("expected at least 3 unfinished actors recovered, got %d", recovered)
	}

	rt2.WaitActorIdle(t, actorPending.ID)
	rt2.WaitActorIdle(t, actorCrash.ID)
	rt2.WaitActorIdle(t, actorOrphan.ID)
	rt2.WaitActorIdle(t, actorStopping.ID)
	rt2.WaitActorIdle(t, childID)

	// Verify (a) pending mailbox actor drained its input and completed turn cleanly.
	var gotPending protocol.Actor
	rt2.GetJSON(t, "/v1/actors/"+actorPending.ID, &gotPending)
	if gotPending.Status != protocol.ActorIdle || gotPending.PendingInputs != 0 || gotPending.LastTurn == nil || gotPending.LastTurn.End != "ok" {
		t.Fatalf("expected pending actor recovered cleanly, got %+v", gotPending)
	}

	// Verify (b) retrySafe re-executed, non-retrySafe got synthetic cut-off error (never executed).
	if safeExecs.Load() != 1 || unsafeExecs.Load() != 0 {
		t.Fatalf("expected safeExecs=1 unsafeExecs=0, got safe=%d unsafe=%d", safeExecs.Load(), unsafeExecs.Load())
	}
	var crashMsgs protocol.MessageListResponse
	rt2.GetJSON(t, "/v1/actors/"+actorCrash.ID+"/messages", &crashMsgs)
	sawSafe, sawCutOff := false, false
	for _, m := range crashMsgs.Items {
		if m.Role == "tool" {
			s := string(m.Data)
			if strings.Contains(s, "safe-reexecuted") {
				sawSafe = true
			}
			if strings.Contains(s, "cut off by an engine restart") {
				sawCutOff = true
			}
		}
	}
	if !sawSafe || !sawCutOff {
		t.Fatalf("expected safe tool result and cut-off synthetic error in history, sawSafe=%v sawCutOff=%v", sawSafe, sawCutOff)
	}

	// Verify (c) orphaned running task marked status="lost" and delivered a wake <notice>.
	var orphanTasks protocol.TaskListResponse
	rt2.GetJSON(t, "/v1/actors/"+actorOrphan.ID+"/tasks", &orphanTasks)
	if len(orphanTasks.Items) != 1 || orphanTasks.Items[0].Status != protocol.TaskLost {
		t.Fatalf("expected orphaned task s1 status=lost, got %+v", orphanTasks.Items)
	}
	var orphanMsgs protocol.MessageListResponse
	rt2.GetJSON(t, "/v1/actors/"+actorOrphan.ID+"/messages", &orphanMsgs)
	sawLostNotice := false
	for _, m := range orphanMsgs.Items {
		if m.Role == "notice" && strings.Contains(string(m.Data), "lost when the engine restarted") {
			sawLostNotice = true
		}
	}
	if !sawLostNotice {
		t.Fatalf("expected lost-task wake notice in orphan actor history, got %+v", orphanMsgs.Items)
	}

	// Verify (d) unfinished cascading abort completed on both parent and child.
	var gotStopping, gotChild protocol.Actor
	rt2.GetJSON(t, "/v1/actors/"+actorStopping.ID, &gotStopping)
	rt2.GetJSON(t, "/v1/actors/"+childID, &gotChild)
	if gotStopping.Status != protocol.ActorIdle || gotChild.Status != protocol.ActorIdle {
		t.Fatalf("expected stopping parent & child aborted to idle, got parent=%s child=%s", gotStopping.Status, gotChild.Status)
	}
	if gotStopping.LastTurn == nil || gotStopping.LastTurn.End != "interrupted" {
		t.Fatalf("expected stopping parent lastTurn=interrupted, got %+v", gotStopping.LastTurn)
	}
}

func TestConcurrencyLimitAndGracefulShutdownDrain(t *testing.T) {
	harness.Spec(t, "HAR-019")

	// Part 1: Turn concurrency semaphore caps simultaneous provider turns to MaxConcurrentTurns=2.
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{MaxConcurrentTurns: 2})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", nil)

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Concurrency test agent."},
		Inputs:       []protocol.AgentInputDef{{Type: "ping", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// conc-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "conc", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// conc-v1",
	}, "", nil)

	peak := rt.SetConcurrencyProbe("fake", 80*time.Millisecond)
	rt.PauseAutoWake()

	actorIDs := make([]string, 5)
	for i := range actorIDs {
		var res protocol.CreateActorResponse
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/conc/actors", protocol.CreateActorRequest{
			Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		}, "", &res)
		actorIDs[i] = res.Actor.ID
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+res.Actor.ID+"/inputs", protocol.SendInputRequest{
			Type: "ping", Payload: json.RawMessage(`{"n":1}`),
		}, "", nil)
	}
	rt.ResumeAutoWake()

	// Wake all 5 actors simultaneously.
	for _, id := range actorIDs {
		rt.WakeActor(id)
	}
	for _, id := range actorIDs {
		rt.WaitActorIdle(t, id)
	}

	if p := peak(); p > 2 || p == 0 {
		t.Fatalf("expected peak concurrent turns in [1, 2], got %d", p)
	}
	for _, id := range actorIDs {
		var a protocol.Actor
		rt.GetJSON(t, "/v1/actors/"+id, &a)
		if a.Status != protocol.ActorIdle || a.LastTurn == nil || a.LastTurn.End != "ok" {
			t.Fatalf("expected actor %s completed ok, got %+v", id, a)
		}
	}

	// Part 2: Graceful Close(ctx) preserves unfinished durable state in SQLite when grace deadline expires,
	// and blocks any subsequent Wake calls from starting new turns.
	started := make(chan struct{})
	rt.BlockNextFakeGenerate("fake", started)

	var blockRes protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/conc/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &blockRes)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+blockRes.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "ping", Payload: json.RawMessage(`{"hang":true}`),
	}, "", nil)
	<-started

	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	closeErr := rt.CloseHarness(shortCtx)
	if closeErr == nil {
		t.Fatalf("expected DeadlineExceeded error when turn did not finish within grace period")
	}

	// Because Close timed out without user-aborting, the actor MUST remain status="working" in SQLite
	// so the next process's RecoverAll resumes it cleanly!
	var afterClose protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+blockRes.Actor.ID, &afterClose)
	if afterClose.Status != protocol.ActorWorking {
		t.Fatalf("expected actor to remain working in SQLite after forced shutdown drain, got %s (lastTurn=%+v)", afterClose.Status, afterClose.LastTurn)
	}

	// Subsequent Wake calls after Close must NOT start new turns.
	rt.ResetFakeRequests("fake")
	rt.ClearGenerateHook("fake")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorIDs[0]+"/inputs", protocol.SendInputRequest{
		Type: "ping", Payload: json.RawMessage(`{"afterClose":true}`),
	}, "", nil)
	time.Sleep(50 * time.Millisecond)
	if reqs := rt.FakeProviderRequests("fake"); len(reqs) != 0 {
		t.Fatalf("expected 0 provider calls after CloseHarness, got %d", len(reqs))
	}
}

func TestDetachedAsyncBashAndCodeTasks(t *testing.T) {
	harness.Spec(t, "HAR-020")

	rt := setupHarnessRuntime(t)

	// Create and connect a loopback machine daemon for bash execution.
	var createdMachine protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "async-box", Agents: protocol.AllAgents()}, "", &createdMachine)
	rt.StartLoopbackDaemon(t, createdMachine.Machine.ID, createdMachine.Token)

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Machine:      true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Async task runner."},
		Inputs:       []protocol.AgentInputDef{{Type: "cmd", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// async-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "asyncer", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// async-v1",
	}, "", nil)

	var created protocol.CreateActorResponse
	createResp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/asyncer/actors", protocol.CreateActorRequest{
		Model:   protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		Machine: &protocol.CreateActorMachine{ID: createdMachine.Machine.ID, Cwd: t.TempDir()},
	}, "", &created)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create async actor failed: %d", createResp.StatusCode)
	}
	actorID := created.Actor.ID

	// 1. Detached bash with wait: 0 -> returns immediately, finishes in background, delivers EXACTLY ONE <notice> waking actor!
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{
		ID:        "tc_bash_detach",
		Name:      "bash",
		Arguments: json.RawMessage(`{"command":"sleep 0.25 && echo detached-bash-ok","wait":0}`),
	})
	rt.EnqueueFakeReply("fake", "Started bash in background.")
	// Reply for the wake turn triggered when background bash completes:
	rt.EnqueueFakeReply("fake", "Saw detached bash completion.")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "cmd", Payload: json.RawMessage(`{"step":"detach-bash"}`),
	}, "", nil)

	// Wait until background bash finishes and triggers the second turn.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var msgs protocol.MessageListResponse
		rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &msgs)
		if strings.Contains(marshalToString(msgs.Items), "Saw detached bash completion.") {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	rt.WaitActorIdle(t, actorID)

	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &msgs)
	bashNoticeCount := 0
	sawRunningBg := false
	for _, m := range msgs.Items {
		s := string(m.Data)
		if m.Role == "tool" && strings.Contains(s, "Running in background") {
			sawRunningBg = true
		}
		if m.Role == "notice" && strings.Contains(s, "detached-bash-ok") {
			bashNoticeCount++
		}
	}
	if !sawRunningBg {
		t.Fatalf("expected immediate 'Running in background' tool result for wait:0 bash")
	}
	if bashNoticeCount != 1 {
		t.Fatalf("expected exactly 1 completion notice for detached bash, got %d", bashNoticeCount)
	}

	// 2. Detached bash with wait: 0 on a long sleep, then cancelled via stop({ id: "b2" }) -> status=stopped, NO duplicate notice!
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{
		ID:        "tc_bash_long",
		Name:      "bash",
		Arguments: json.RawMessage(`{"command":"sleep 30 && echo should-never-finish","wait":0}`),
	})
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{
		ID:        "tc_stop_b2",
		Name:      "stop",
		Arguments: json.RawMessage(`{"id":"b2"}`),
	})
	rt.EnqueueFakeReply("fake", "Stopped b2 cleanly.")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "cmd", Payload: json.RawMessage(`{"step":"stop-bash"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	time.Sleep(100 * time.Millisecond)
	var tasks protocol.TaskListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/tasks", &tasks)
	var b2Status protocol.TaskStatus
	for _, tk := range tasks.Items {
		if tk.ID == "b2" {
			b2Status = tk.Status
		}
	}
	if b2Status != protocol.TaskStopped {
		t.Fatalf("expected task b2 status=stopped after stop(), got %q (all=%+v)", b2Status, tasks.Items)
	}
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &msgs)
	for _, m := range msgs.Items {
		// By its name as a notice gives it: a path in another notice may hold "b2" by chance.
		if m.Role == "notice" && strings.Contains(string(m.Data), "task b2 ") {
			t.Fatalf("expected NO completion notice for stopped task b2, found: %s", string(m.Data))
		}
	}

	// 3. Detached code task with wait: 0 -> detaches immediately and wakes actor with <notice> on completion!
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{
		ID:   "tc_code_detach",
		Name: "code",
		Arguments: json.RawMessage(`{
			"label": "async-js",
			"wait": 0,
			"code": "await sleep(0.15); return { answer: 'code-bg-done' };"
		}`),
	})
	rt.EnqueueFakeReply("fake", "Code running in background.")
	rt.EnqueueFakeReply("fake", "Acknowledged code completion.")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "cmd", Payload: json.RawMessage(`{"step":"detach-code"}`),
	}, "", nil)

	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &msgs)
		if strings.Contains(marshalToString(msgs.Items), "Acknowledged code completion.") {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	rt.WaitActorIdle(t, actorID)

	codeNoticeCount := 0
	for _, m := range msgs.Items {
		if m.Role == "notice" && strings.Contains(string(m.Data), "code-bg-done") {
			codeNoticeCount++
		}
	}
	if codeNoticeCount != 1 {
		t.Fatalf("expected exactly 1 completion notice for detached code task, got %d", codeNoticeCount)
	}
}

// A model that reads less than its context window is compacted at 80% of what it reads.
func TestCompactionThresholdIsOfWhatTheModelReads(t *testing.T) {
	t.Run("A conversation is compacted at 80% of what its model reads", func(t *testing.T) {
		rt := setupHarnessRuntime(t)
		// Only the threshold is left to the model; a small part is kept, so there is something
		// to compact.
		retain := 20
		def := protocol.AgentDefinition{
			Providers: []protocol.AgentProviderDef{{ID: "fake", Compaction: map[string]protocol.ModelCompaction{
				"fake-default": {RetainRecentTokens: &retain},
			}}},
			Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Input limit agent."},
			Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
		}
		rt.RegisterScriptedBundle("// limit-v1", def, nil, nil, nil)
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
			Agent: "limited", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// limit-v1",
		}, "", nil)
		var created protocol.CreateActorResponse
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/limited/actors", protocol.CreateActorRequest{
			Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		}, "", &created)
		actorID := created.Actor.ID
		send := func(text string) {
			rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
				Type: "msg", Payload: json.RawMessage(`{"text":"` + text + `"}`),
			}, "", nil)
			rt.WaitActorIdle(t, actorID)
		}
		compactions := func() int {
			var comps protocol.CompactionListResponse
			rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
			return len(comps.Items)
		}

		// 900 tokens each time: far under 80% of the 128,000-token window.
		rt.EnqueueFakeReplyWithUsage("fake", "Turn 1 answer.", protocol.Usage{TotalInput: 900, Input: 900, Output: 10})
		send("turn 1")
		rt.EnqueueFakeReplyWithUsage("fake", "Turn 2 answer.", protocol.Usage{TotalInput: 900, Input: 900, Output: 10})
		send("turn 2")
		if n := compactions(); n != 0 {
			t.Fatalf("expected no compaction under the window's threshold, got %d", n)
		}

		// A model that reads 1,000 tokens of it is compacted at 800.
		rt.SetFakeMaxInput("fake", 1000)
		rt.EnqueueFakeReply("fake", "Summary of the conversation.")
		rt.EnqueueFakeReply("fake", "Turn 3 answer.")
		send("turn 3")
		if n := compactions(); n != 1 {
			t.Fatalf("expected one compaction at 80%% of what the model reads, got %d", n)
		}
	})
}

func TestAutoAndReactiveCompaction(t *testing.T) {
	harness.Spec(t, "HAR-021")

	rt := setupHarnessRuntime(t)

	thresh := 120
	retain := 20
	def := protocol.AgentDefinition{
		Providers: []protocol.AgentProviderDef{{
			ID: "fake",
			Compaction: map[string]protocol.ModelCompaction{
				"fake-default": {
					ThresholdTokens:    &thresh,
					RetainRecentTokens: &retain,
				},
			},
		}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Compaction test agent."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// cmp-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "compactor", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// cmp-v1",
	}, "", nil)

	var created protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/compactor/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &created)
	actorID := created.Actor.ID

	// --- Part 1: Proactive auto-compaction when history estimate exceeds per-model thresholdTokens (120) ---
	longText := strings.Repeat("token-padding-word ", 35) // ~665 bytes -> ~166 estimated tokens
	rt.EnqueueFakeReplyWithUsage("fake", longText, protocol.Usage{TotalInput: 50, Input: 50, Output: 180})
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"turn 1"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	// Turn 2 enters with estimated history > 120 tokens -> proactive compaction runs BEFORE the provider call!
	// First Generate call is the compaction summary, second Generate call is Turn 2's actual answer.
	rt.EnqueueFakeReply("fake", "Proactive summary of turn 1.")
	rt.EnqueueFakeReply("fake", "Turn 2 answer after proactive compaction.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"turn 2"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	var comps protocol.CompactionListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
	if len(comps.Items) != 1 {
		t.Fatalf("expected 1 proactive compaction record, got %d (%+v)", len(comps.Items), comps.Items)
	}
	if comps.Items[0].KeepFromSeq <= 1 {
		t.Fatalf("expected keepFromSeq > 1, got %d", comps.Items[0].KeepFromSeq)
	}
	if !strings.Contains(string(comps.Items[0].Replacement[0]), "Proactive summary of turn 1.") {
		t.Fatalf("expected summary text in compaction replacement, got %s", string(comps.Items[0].Replacement[0]))
	}

	// Non-destructive: ALL original messages are still stored and retrievable!
	var allMsgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+actorID+"/messages", &allMsgs)
	sawTurn1, sawPostNotice := false, false
	for _, m := range allMsgs.Items {
		if strings.Contains(string(m.Data), "turn 1") {
			sawTurn1 = true
		}
		if m.Role == "notice" && strings.Contains(string(m.Data), "Conversation compacted.") {
			sawPostNotice = true
		}
	}
	if !sawTurn1 || !sawPostNotice {
		t.Fatalf("expected non-destructive history + post-compaction notice (sawTurn1=%v sawPostNotice=%v)", sawTurn1, sawPostNotice)
	}

	// --- Part 2: Reactive compaction on FailureContextLength ---
	// Next Generate returns FailureContextLength -> harness automatically compacts (Generate #2 = summary)
	// and retries the turn (Generate #3 = final answer)!
	rt.EnqueueFakeError("fake", protocol.FailureContextLength, false, "context_length_exceeded")
	rt.EnqueueFakeReply("fake", "Reactive summary after overflow.")
	rt.EnqueueFakeReply("fake", "Recovered from context overflow.")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"turn 3 overflow"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+actorID, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected turn 3 to recover via reactive compaction, got %+v", actor.LastTurn)
	}
	rt.GetJSON(t, "/v1/actors/"+actorID+"/compactions", &comps)
	if len(comps.Items) != 2 {
		t.Fatalf("expected 2 compaction records after reactive compaction, got %d", len(comps.Items))
	}
}

// A model the catalog says takes no images is sent none, and so is a model the catalog does not
// list.
func TestImagesGoOnlyToModelsThatTakeThem(t *testing.T) {
	t.Run("An image or file goes only to a model that takes it", func(t *testing.T) {
		rt := setupHarnessRuntime(t)
		pngB64 := base64.StdEncoding.EncodeToString(minimalValidPNG)
		def := protocol.AgentDefinition{
			Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
			Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Image agent."},
			Tools:        []protocol.AgentToolDef{{Name: "fetch_image", Description: "Returns an image", Schema: map[string]any{"type": "object"}}},
			Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
		}
		rt.RegisterScriptedBundle("// img-v1", def, func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
			b, _ := json.Marshal([]protocol.ContentPart{{Type: "image", MediaType: "image/png", Filename: "badge.png", Data: pngB64}})
			return protocol.CallOutcome{OK: true, Value: b}
		}, nil, nil)
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
			Agent: "img", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// img-v1",
		}, "", nil)
		// This model, the catalog says, takes text only; the other the catalog does not list.
		rt.SetFakeModelInput("fake", "fake-default", []string{"text"})
		for _, model := range []string{"fake-default", "fake-unlisted"} {
			var created protocol.CreateActorResponse
			rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/img/actors", protocol.CreateActorRequest{
				Model: protocol.ActorModel{Provider: "fake", ID: model, Reasoning: protocol.ReasoningLow},
			}, "", &created)
			actorID := created.Actor.ID
			before := len(rt.FakeProviderRequests("fake"))
			rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "tc_img", Name: "fetch_image", Arguments: json.RawMessage(`{}`)})
			rt.EnqueueFakeReply("fake", "Noted.")
			rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
				Type: "msg", Payload: json.RawMessage(`{"text":"look"}`),
			}, "", nil)
			rt.WaitActorIdle(t, actorID)

			reqs := rt.FakeProviderRequests("fake")
			if len(reqs) < before+2 {
				t.Fatalf("%s: expected 2 provider calls, got %d", model, len(reqs)-before)
			}
			left := false
			for _, m := range reqs[before+1].Messages {
				for _, p := range m.Parts {
					if p.Type == "image" {
						t.Fatalf("%s: expected no image sent to a model that takes none, got one in a %s message", model, m.Role)
					}
					if p.Type == "text" && strings.Contains(p.Text, "badge.png") && strings.Contains(p.Text, "does not support images") {
						left = true
					}
				}
			}
			if !left {
				t.Fatalf("%s: expected the image to be sent as a line saying it was left out", model)
			}
		}
	})
}

func TestMultimodalContentPartsAndProviderPayloads(t *testing.T) {
	harness.Spec(t, "HAR-022")

	rt := setupHarnessRuntime(t)

	// Connect loopback daemon for `show` image verification via bash.
	var createdMachine protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "mm-box", Agents: protocol.AllAgents()}, "", &createdMachine)
	rt.StartLoopbackDaemon(t, createdMachine.Machine.ID, createdMachine.Token)

	pngB64 := base64.StdEncoding.EncodeToString(minimalValidPNG)
	pdfBytes := []byte("%PDF-1.4\n%fake-pdf\n")
	pdfB64 := base64.StdEncoding.EncodeToString(pdfBytes)

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Machine:      true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Multimodal agent."},
		Tools: []protocol.AgentToolDef{
			{Name: "fetch_assets", Description: "Returns image and PDF parts", Schema: map[string]any{"type": "object"}},
		},
		Inputs: []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}

	rt.RegisterScriptedBundle("// mm-v1", def, func(name string, _ json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		if name == "fetch_assets" {
			parts := []protocol.ContentPart{
				{Type: "text", Text: "Here are your assets:"},
				{Type: "image", MediaType: "image/png", Filename: "badge.png", Data: pngB64},
				{Type: "file", MediaType: "application/pdf", Filename: "report.pdf", Data: pdfB64},
			}
			b, _ := json.Marshal(parts)
			return protocol.CallOutcome{OK: true, Value: b}
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}
	}, nil, nil)

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "mm", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// mm-v1",
	}, "", nil)

	var created protocol.CreateActorResponse
	createResp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/mm/actors", protocol.CreateActorRequest{
		Model:   protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		Machine: &protocol.CreateActorMachine{ID: createdMachine.Machine.ID, Cwd: t.TempDir()},
	}, "", &created)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create mm actor failed: %d", createResp.StatusCode)
	}
	actorID := created.Actor.ID

	// Turn calls both `fetch_assets` (image + file ContentParts) AND `bash` (`show chart.png`).
	// `fake` provider has Images: true, Files: false -> images hydrated as base64, PDF file gracefully downgraded to text!
	bashCmd := "printf '" + base64ToOctalEscapes(minimalValidPNG) + "' > chart.png && show chart.png"
	bashArgs, _ := json.Marshal(map[string]any{"command": bashCmd})
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "tc_assets", Name: "fetch_assets", Arguments: json.RawMessage(`{}`)},
		protocol.ToolCall{ID: "tc_show", Name: "bash", Arguments: bashArgs},
	)
	rt.EnqueueFakeReply("fake", "Inspected both images and noted the file.")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"inspect assets"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) < 2 {
		t.Fatalf("expected >=2 provider calls, got %d", len(reqs))
	}
	secondReq := reqs[1]
	hydratedImages := 0
	downgradedFile := false
	for _, m := range secondReq.Messages {
		if m.Role != "tool" {
			continue
		}
		for _, p := range m.Parts {
			if p.Type == "image" && p.Data == pngB64 && p.MediaType == "image/png" {
				hydratedImages++
			}
			if p.Type == "text" && strings.Contains(p.Text, "report.pdf") && strings.Contains(p.Text, "does not support files") {
				downgradedFile = true
			}
		}
	}
	if hydratedImages < 2 {
		t.Fatalf("expected 2 hydrated base64 image parts (from bundle tool + bash show), got %d", hydratedImages)
	}
	if !downgradedFile {
		t.Fatalf("expected file part to downgrade cleanly when provider lacks Files capability")
	}

	// Verify real Anthropic and OpenAI provider wire payloads encode image & file ContentParts properly!
	var mu sync.Mutex
	var anthropicBody, openaiBody string
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf [64 * 1024]byte
		n, _ := r.Body.Read(buf[:])
		body := string(buf[:n])
		mu.Lock()
		if strings.Contains(r.URL.Path, "/messages") {
			anthropicBody = body
			mu.Unlock()
			harness.WriteAnthropicStream(t, w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}`)
			return
		}
		openaiBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.4","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":5}}`))
	}))
	defer mockSrv.Close()

	parts := []protocol.ContentPart{
		{Type: "text", Text: "Look closely"},
		{Type: "image", MediaType: "image/png", Filename: "badge.png", Data: pngB64},
		{Type: "file", MediaType: "application/pdf", Filename: "report.pdf", Data: pdfB64},
	}

	if _, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic",
		APIKey:   "sk-ant-test",
		BaseURL:  mockSrv.URL,
		Model:    "claude-sonnet-4-6",
		Messages: []harness.TurnMessage{{Role: "user", Text: "Look closely", Parts: parts}},
	}); pe != nil {
		t.Fatalf("anthropic multimodal Generate failed: %+v", pe)
	}
	if _, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "openai",
		APIKey:   "sk-openai-test",
		BaseURL:  mockSrv.URL,
		Model:    "gpt-5.4",
		Messages: []harness.TurnMessage{{Role: "user", Text: "Look closely", Parts: parts}},
	}); pe != nil {
		t.Fatalf("openai multimodal Generate failed: %+v", pe)
	}

	mu.Lock()
	aBody, oBody := anthropicBody, openaiBody
	mu.Unlock()

	if !strings.Contains(aBody, `"type":"image"`) || !strings.Contains(aBody, `"type":"document"`) || !strings.Contains(aBody, pngB64) || !strings.Contains(aBody, pdfB64) {
		t.Fatalf("anthropic payload missing image/document base64 blocks: %s", aBody)
	}
	if !strings.Contains(oBody, `"type":"input_image"`) || !strings.Contains(oBody, `"type":"input_file"`) || !strings.Contains(oBody, "data:image/png;base64,"+pngB64) || !strings.Contains(oBody, "data:application/pdf;base64,"+pdfB64) {
		t.Fatalf("openai payload missing input_image/input_file blocks: %s", oBody)
	}
}

func TestReasoningBindingPromptFingerprint(t *testing.T) {
	harness.Spec(t, "HAR-023")

	rt := setupHarnessRuntime(t)

	defV1 := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "System instructions version 1."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	defV2 := defV1
	defV2.Instructions = protocol.AgentInstructionsDef{Kind: "static", Text: "System instructions version 2 (changed!)."}

	rt.RegisterScriptedBundle("// fp-v1", defV1, nil, nil, nil)
	rt.RegisterScriptedBundle("// fp-v2", defV2, nil, nil, nil)

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "fp", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// fp-v1",
	}, "", nil)

	var created protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/fp/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &created)
	actorID := created.Actor.ID

	// Turn 1: produces assistant message with reasoning block stamped with fingerprint(v1).
	rt.EnqueueFakeReply("fake", "Answer 1.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"n":1}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	// Turn 2: same deployment & instructions -> fingerprint matches -> Turn 1 reasoning IS preserved!
	rt.EnqueueFakeReply("fake", "Answer 2.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"n":2}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests so far, got %d", len(reqs))
	}
	turn2HasReasoning := false
	for _, m := range reqs[1].Messages {
		if m.Role == "assistant" && m.Assistant != nil {
			for _, b := range m.Assistant.Content {
				if b["type"] == "reasoning" {
					turn2HasReasoning = true
				}
			}
		}
	}
	if !turn2HasReasoning {
		t.Fatalf("expected Turn 1 reasoning block to be preserved when prompt fingerprint is unchanged")
	}

	// Deploy v2 with changed instructions -> unpinned actor auto-upgrades on Turn 3 -> fingerprint changes!
	// Turn 3 MUST strip reasoning blocks from Turn 1 & Turn 2 via WithoutReasoning().
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "fp", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// fp-v2",
	}, "", nil)
	rt.EnqueueFakeReply("fake", "Answer 3 on v2.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"n":3}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	reqs = rt.FakeProviderRequests("fake")
	if len(reqs) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	assistantCount := 0
	for _, m := range reqs[2].Messages {
		if m.Role == "assistant" && m.Assistant != nil {
			assistantCount++
			for _, b := range m.Assistant.Content {
				if b["type"] == "reasoning" {
					t.Fatalf("expected stale reasoning to be stripped when prompt fingerprint changed, found block: %+v", b)
				}
			}
		}
	}
	if assistantCount < 2 {
		t.Fatalf("expected >=2 prior assistant messages in Turn 3 request, got %d", assistantCount)
	}
}

func TestMCPEgressSSRFGuard(t *testing.T) {
	harness.Spec(t, "HAR-024")

	// Start a loopback HTTP server (127.0.0.1) pretending to be an internal metadata/MCP endpoint.
	var hit atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`))
	}))
	defer internalSrv.Close()

	// 1. Direct egress-hardened MCP client refuses loopback before any HTTP request is transmitted.
	err := harness.CallMCPBlocked(internalSrv.URL)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "egress blocked") {
		t.Fatalf("expected egress blocked error against %s, got: %v", internalSrv.URL, err)
	}
	if hit.Load() != 0 {
		t.Fatalf("internal loopback server was reached despite egress guard (hits=%d)", hit.Load())
	}

	// 2. End-to-end inside a Runtime configured with BlockPrivateMCP: true (matching acentric-server default).
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{BlockPrivateMCP: true})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", nil)

	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		MCP:          true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "MCP SSRF test agent."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// ssrf-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "ssrf", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// ssrf-v1",
	}, "", nil)

	var created protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/ssrf/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &created)

	rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/actors/"+created.Actor.ID+"/mcps/internal", protocol.UpsertMCPRequest{
		URL: internalSrv.URL,
	}, "", nil)
	rt.EnqueueFakeReply("fake", "Done.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"probe"}`),
	}, "", nil)
	rt.WaitActorIdle(t, created.Actor.ID)

	if hit.Load() != 0 {
		t.Fatalf("internal loopback MCP endpoint was hit during turn despite BlockPrivateMCP=true (hits=%d)", hit.Load())
	}
}

func marshalToString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func base64ToOctalEscapes(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		sb.WriteString("\\")
		// 3-digit octal escape for POSIX printf
		d1 := (c >> 6) & 7
		d2 := (c >> 3) & 7
		d3 := c & 7
		sb.WriteByte('0' + d1)
		sb.WriteByte('0' + d2)
		sb.WriteByte('0' + d3)
	}
	return sb.String()
}
