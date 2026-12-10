package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

func TestCronNonWholeHourTimezonesLeapDayAndSunday7(t *testing.T) {
	// 1. Asia/Kolkata (UTC+05:30): 09:00 IST from 00:01 IST (18:31 UTC previous day).
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("LoadLocation Asia/Kolkata: %v", err)
	}
	afterIST := time.Date(2026, 3, 10, 0, 1, 0, 0, ist)
	next, err := NextCronRun("0 9 * * *", "Asia/Kolkata", afterIST)
	if err != nil {
		t.Fatalf("NextCronRun Asia/Kolkata: %v", err)
	}
	wantIST := time.Date(2026, 3, 10, 9, 0, 0, 0, ist).UTC()
	if !next.Equal(wantIST) {
		t.Fatalf("NextCronRun Asia/Kolkata = %s, want %s", next, wantIST)
	}

	// 2. Asia/Kathmandu (UTC+05:45): 08:15 NPT from 00:05 NPT.
	npt, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatalf("LoadLocation Asia/Kathmandu: %v", err)
	}
	afterNPT := time.Date(2026, 3, 10, 0, 5, 0, 0, npt)
	next, err = NextCronRun("15 8 * * *", "Asia/Kathmandu", afterNPT)
	if err != nil {
		t.Fatalf("NextCronRun Asia/Kathmandu: %v", err)
	}
	wantNPT := time.Date(2026, 3, 10, 8, 15, 0, 0, npt).UTC()
	if !next.Equal(wantNPT) {
		t.Fatalf("NextCronRun Asia/Kathmandu = %s, want %s", next, wantNPT)
	}

	// 3. Leap day ("0 0 29 2 *") from non-leap year 2026 must find 2028-02-29T00:00Z.
	next, err = NextCronRun("0 0 29 2 *", "UTC", time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NextCronRun leap day: %v", err)
	}
	wantLeap := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)
	if !next.Equal(wantLeap) {
		t.Fatalf("NextCronRun leap day = %s, want %s", next, wantLeap)
	}

	// 4. Impossible date ("0 0 31 2 *") terminates with an error.
	if _, err := NextCronRun("0 0 31 2 *", "UTC", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("expected error for impossible Feb 31 cron")
	}

	// 5. dow = 7 accepted as Sunday.
	next, err = NextCronRun("0 12 * * 7", "UTC", time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)) // Monday
	if err != nil || next.Weekday() != time.Sunday {
		t.Fatalf("NextCronRun dow=7 = (%s, %v), want Sunday", next, err)
	}
}

func TestHandleToolProxyIsolationStopStoreAndCapabilities(t *testing.T) {
	ctx := context.Background()
	store := newMemEngineStore()
	blobs := newMemBlobs()
	bus := newMemBus()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x77}, 32))
	reg := providers.NewRegistry()
	reg.Register(&stubProvider{})

	defMachine := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "stub"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "hi"},
		Machine:      true,
		Tools:        []protocol.AgentToolDef{{Name: "lookup", Codemode: true, Description: "lookup tool"}},
	}
	digest, _ := blobs.Put(ctx, []byte("// bundle"))
	store.agents["agt_1"] = agents.AgentRecord{ID: "agt_1", Name: "ops", ActiveVersion: 1, ActiveDeployID: "dep_1", LatestVersion: 1, LatestDeployID: "dep_1"}
	store.deployments["dep_1"] = agents.DeploymentRecord{ID: "dep_1", AgentID: "agt_1", Version: 1, Hash: "h1", BlobDigest: digest, Definition: defMachine}

	m1 := "mch_1"
	cwd := "/tmp"
	store.actors["act_1"] = ActorRecord{
		ID: "act_1", AgentID: "agt_1", DeploymentID: "dep_1", DeploymentVersion: 1,
		Model:     protocol.ActorModel{Provider: "stub", ID: "stub-default"},
		MachineID: &m1, MachineCwd: &cwd, Status: protocol.ActorIdle, Epoch: 1,
	}
	parentID := "act_1"
	parentName := "researcher"
	store.actors["act_child"] = ActorRecord{
		ID: "act_child", AgentID: "agt_1", DeploymentID: "dep_1", DeploymentVersion: 1,
		Model:    protocol.ActorModel{Provider: "stub", ID: "stub-default"},
		ParentID: &parentID, ParentName: &parentName, Status: protocol.ActorIdle, Epoch: 1,
	}
	archivedParent := "act_arch"
	store.actors[archivedParent] = ActorRecord{
		ID: archivedParent, AgentID: "agt_1", DeploymentID: "dep_1", DeploymentVersion: 1,
		Model:  protocol.ActorModel{Provider: "stub", ID: "stub-default"},
		Status: protocol.ActorArchived, Epoch: 1,
	}

	actors := NewActorService(store, blobs, bus, sealer, &stubExecutor{def: defMachine}, reg, func() time.Time { return time.Unix(1700000000, 0) })
	h := NewHarness(store, blobs, bus, sealer, &stubExecutor{def: defMachine}, reg, actors, nil, nil, nil, nil, func() time.Time { return time.Unix(1700000000, 0) }, HarnessOptions{})

	// 1. HandleToolProxy rejects wrong machineID and empty machineID, allows bound machineID.
	if _, err := h.HandleToolProxy(ctx, "mch_other", protocol.DaemonToolProxyRequest{ActorID: "act_1", Op: "servers"}); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("HandleToolProxy wrong machine = %v, want ErrForbidden", err)
	}
	if _, err := h.HandleToolProxy(ctx, "", protocol.DaemonToolProxyRequest{ActorID: "act_1", Op: "servers"}); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("HandleToolProxy empty machine = %v, want ErrForbidden", err)
	}
	if _, err := h.HandleToolProxy(ctx, "mch_1", protocol.DaemonToolProxyRequest{ActorID: "act_1", Op: "describe", Name: "lookup"}); err != nil {
		t.Fatalf("HandleToolProxy bound machine describe: %v", err)
	}

	// 2. Capability gate rejects web_search when WebSearch:false and scheduled code when machine:true.
	actRec := store.actors["act_1"]
	depRec := store.deployments["dep_1"]
	agRec := store.agents["agt_1"]
	res := h.runTool(ctx, &actRec, &agRec, &depRec, "// bundle", protocol.ToolCall{ID: "c1", Name: "schedule", Arguments: json.RawMessage(`{"code":"return 1","in":10}`)})
	if !res.isError || !strings.Contains(res.text, "scheduled code requires") {
		t.Fatalf("expected scheduled code capability gate error, got %+v", res)
	}
	res = h.runTool(ctx, &actRec, &agRec, &depRec, "// bundle", protocol.ToolCall{ID: "c2", Name: "web_search", Arguments: json.RawMessage(`{"query":"go"}`)})
	if !res.isError || !strings.Contains(res.text, "web_search is not enabled") {
		t.Fatalf("expected web_search capability gate error, got %+v", res)
	}

	// 3. toolStop matches subagent by ParentName and does not overwrite already-done tasks.
	_ = store.CreateTask(ctx, TaskRecord{ID: "s1", ActorID: "act_1", Kind: protocol.TaskCode, Status: protocol.TaskDone})
	stopDone := h.toolStop(ctx, &actRec, json.RawMessage(`{"id":"s1"}`))
	if stopDone.isError {
		t.Fatalf("toolStop(done task) unexpected error: %+v", stopDone)
	}
	if tk, _ := store.GetTask(ctx, "act_1", "s1"); tk.Status != protocol.TaskDone {
		t.Fatalf("toolStop overwrote finished task status to %q", tk.Status)
	}
	stopSub := h.toolStop(ctx, &actRec, json.RawMessage(`{"id":"researcher"}`))
	if stopSub.isError {
		t.Fatalf("toolStop by ParentName failed: %+v", stopSub)
	}

	// 4. actorCodeHost: StoreGet("") does not return another key; StoreSet allows in-place overwrite near 10 MiB cap.
	host := &actorCodeHost{h: h, actor: &actRec, agent: &agRec, dep: &depRec}
	if err := host.StoreSet(ctx, "alpha", json.RawMessage(`"hello"`)); err != nil {
		t.Fatalf("StoreSet alpha: %v", err)
	}
	if val, ok, err := host.StoreGet(ctx, ""); err != nil || ok || len(val) != 0 {
		t.Fatalf("StoreGet(\"\") = (%s, %v, %v), want not found", val, ok, err)
	}
	big := json.RawMessage(`"` + strings.Repeat("x", 6<<20) + `"`)
	if err := host.StoreSet(ctx, "big", big); err != nil {
		t.Fatalf("StoreSet 6 MiB: %v", err)
	}
	big2 := json.RawMessage(`"` + strings.Repeat("y", 5<<20) + `"`)
	if err := host.StoreSet(ctx, "big", big2); err != nil {
		t.Fatalf("in-place overwrite 6 MiB -> 5 MiB unexpectedly failed: %v", err)
	}

	// 5. remainingDuration avoids int64 overflow on huge epoch + sleep durations; codeTimeoutOf caps huge timeouts.
	rem := remainingDuration(1_800_000_000_000, 365*24*time.Hour, 1_800_000_001_000)
	if rem <= 0 {
		t.Fatalf("remainingDuration overflowed: %v", rem)
	}
	if to := codeTimeoutOf(1 << 40); to > 24*time.Hour || to <= 0 {
		t.Fatalf("codeTimeoutOf huge seconds = %v, want capped <= 24h", to)
	}

	// 6. toolSchedule rejects negative maxRuns; fireSchedule stops note schedule on archived actor; bashOutcome caps images at 5.
	schedRes := h.toolSchedule(ctx, &actRec, &depRec, json.RawMessage(`{"note":"hi","cron":{"expression":"* * * * *","maxRuns":-1}}`))
	if !schedRes.isError {
		t.Fatalf("expected error for negative maxRuns, got %+v", schedRes)
	}
	_ = store.CreateTask(ctx, TaskRecord{
		ID: "t1", ActorID: archivedParent, Kind: protocol.TaskSchedule, Status: protocol.TaskRunning,
		SpecJSON: json.RawMessage(`{"note":"ping","in":1}`),
	})
	tk, _ := store.GetTask(ctx, archivedParent, "t1")
	h.fireSchedule(ctx, *tk, time.Unix(1700000000, 0))
	if updated, _ := store.GetTask(ctx, archivedParent, "t1"); updated.Status != protocol.TaskStopped {
		t.Fatalf("expected note schedule on archived actor to stop, got %q", updated.Status)
	}
	imgs := make([]protocol.ShownImage, 8)
	pngB64 := base64.StdEncoding.EncodeToString([]byte("fake-png"))
	for i := range imgs {
		imgs[i] = protocol.ShownImage{Path: fmt.Sprintf("img%d.png", i), MediaType: "image/png", Data: pngB64}
	}
	out := h.bashOutcome("act_1", "b1", machines.MachineExecResult{Images: imgs}, nil)
	// parts = [text summary, img0..img4] => 6 parts max (1 text + 5 images)
	if len(out.parts) != 1+codeMaxImages {
		t.Fatalf("bashOutcome image parts = %d, want %d", len(out.parts)-1, codeMaxImages)
	}

	// 7. toolMessageAgent rejects messaging archived parent or archived child.
	childOfArchived := ActorRecord{ID: "act_orphan", ParentID: &archivedParent}
	msgRes := h.toolMessageAgent(ctx, &childOfArchived, "call_1", json.RawMessage(`{"to":"parent","message":"done"}`))
	if !msgRes.isError || !strings.Contains(msgRes.text, "archived") {
		t.Fatalf("expected archived parent error, got %+v", msgRes)
	}
	archChild := store.actors["act_child"]
	archChild.Status = protocol.ActorArchived
	store.actors["act_child"] = archChild
	msgRes = h.toolMessageAgent(ctx, &actRec, "call_2", json.RawMessage(`{"to":"researcher","message":"hi"}`))
	if !msgRes.isError || !strings.Contains(msgRes.text, "archived") {
		t.Fatalf("expected archived subagent error, got %+v", msgRes)
	}
}

func TestBuildOfferedToolsSymmetricalCodemodeNames(t *testing.T) {
	h := NewHarness(newMemEngineStore(), newMemBlobs(), newMemBus(), nil, nil, providers.NewRegistry(), nil, nil, nil, nil, nil, nil, HarnessOptions{})
	prov := &stubProvider{}
	actor := &ActorRecord{ID: "act_1", Model: protocol.ActorModel{Provider: "stub", ID: "stub-default"}}

	findTool := func(tools []providers.ToolSpec, name string) (providers.ToolSpec, bool) {
		for _, tl := range tools {
			if tl.Name == name {
				return tl, true
			}
		}
		return providers.ToolSpec{}, false
	}

	baseTools := []protocol.AgentToolDef{
		{Name: "top_tool", Description: "Direct top-level tool"},
		{Name: "get_customer", Description: "Fetch customer", Codemode: true},
		{Name: "refund_order", Description: "Refund order", Codemode: true},
	}

	// 1. machine: false -> code tool lists codemode:true names (not top_tool) and MCP hint only when MCP: true.
	codeDep := &agents.DeploymentRecord{Definition: protocol.AgentDefinition{
		Machine: false,
		MCP:     true,
		Tools:   baseTools,
	}}
	codeOffered := h.buildOfferedTools(codeDep, prov, actor)
	if _, ok := findTool(codeOffered, "top_tool"); !ok {
		t.Fatal("expected non-codemode top_tool to be offered directly")
	}
	if _, ok := findTool(codeOffered, "get_customer"); ok {
		t.Fatal("expected codemode tool get_customer to be omitted from top-level tools")
	}
	codeTool, ok := findTool(codeOffered, "code")
	if !ok {
		t.Fatal("expected code tool to be offered when machine: false with codemode tools")
	}
	if !strings.Contains(codeTool.Description, "get_customer, refund_order") || strings.Contains(codeTool.Description, "top_tool") {
		t.Fatalf("unexpected code tool description: %q", codeTool.Description)
	}
	if !strings.Contains(codeTool.Description, "listServers()") {
		t.Fatalf("expected MCP discovery hint in code description: %q", codeTool.Description)
	}

	// 2. machine: true -> bash tool lists the same codemode:true names and omits MCP hint when MCP: false.
	bashDep := &agents.DeploymentRecord{Definition: protocol.AgentDefinition{
		Machine: true,
		MCP:     false,
		Tools:   baseTools,
	}}
	bashOffered := h.buildOfferedTools(bashDep, prov, actor)
	bashTool, ok := findTool(bashOffered, "bash")
	if !ok {
		t.Fatal("expected bash tool to be offered when machine: true")
	}
	if !strings.Contains(bashTool.Description, "get_customer, refund_order") || strings.Contains(bashTool.Description, "top_tool") {
		t.Fatalf("unexpected bash tool description: %q", bashTool.Description)
	}
	if strings.Contains(bashTool.Description, "tools servers") {
		t.Fatalf("unexpected MCP hint in bash description when MCP: false: %q", bashTool.Description)
	}

	// 3. Large codemode toolsets are capped at maxListedCodemodeTools with an overflow summary.
	var many []protocol.AgentToolDef
	for i := 0; i < maxListedCodemodeTools+5; i++ {
		many = append(many, protocol.AgentToolDef{Name: fmt.Sprintf("tool_%02d", i), Codemode: true})
	}
	summary := codemodeToolNamesSummary(many, "`searchTools()`")
	if !strings.Contains(summary, "(and 5 more; use `searchTools()`)") {
		t.Fatalf("expected capped summary for >%d tools, got %q", maxListedCodemodeTools, summary)
	}
	if strings.Contains(summary, fmt.Sprintf("tool_%02d", maxListedCodemodeTools)) {
		t.Fatalf("expected tool_%02d to be truncated from inline summary", maxListedCodemodeTools)
	}
}
