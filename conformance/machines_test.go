package conformance_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// minimalValidPNG is a real 1x1 transparent PNG (67 bytes) for `show` verification.
var minimalValidPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestConnectedMachinesLifecycleCommandsAndFiles(t *testing.T) {
	harness.Spec(t, "MACH-001")
	harness.Spec(t, "MACH-002")
	harness.Spec(t, "MACH-003")
	harness.Spec(t, "MACH-004")
	harness.Spec(t, "MACH-005")
	harness.Spec(t, "MACH-006")
	harness.Spec(t, "MACH-012")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	// [MACH-012] Authorization: create scoped engine keys (manage-only vs run-only vs neither).
	var manageKeyRes, runKeyRes, emptyKeyRes protocol.CreateKeyResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "manage-only", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermMachinesManage},
	}, "", &manageKeyRes)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create manage key: %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "run-only", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermMachinesRun},
	}, "", &runKeyRes)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create run key: %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "actors-only", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermActorsRead},
	}, "", &emptyKeyRes)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create actors-only key: %d", resp.StatusCode)
	}

	anon := rt.NewClient(t)

	// Run-only key cannot create a machine (403 forbidden).
	var errEnv protocol.ErrorEnvelope
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "denied-box", Agents: protocol.AllAgents()}, runKeyRes.Token, &errEnv)
	if resp.StatusCode != http.StatusForbidden || errEnv.Error.Code != protocol.ErrForbidden {
		t.Fatalf("expected 403 forbidden for run-only create machine, got %d %+v", resp.StatusCode, errEnv)
	}
	// Actors-only key cannot list machines (403 forbidden).
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/machines", nil, emptyKeyRes.Token, &errEnv)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for actors-only list machines, got %d", resp.StatusCode)
	}

	// [MACH-001] Create connected machine via manage-only key.
	var created protocol.MachineTokenResponse
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "dev-box", Agents: protocol.AllAgents()}, manageKeyRes.Token, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 create machine, got %d", resp.StatusCode)
	}
	if created.Machine.Kind != protocol.MachineConnected || created.Machine.Enrolled || created.Machine.Online || created.Token == "" {
		t.Fatalf("unexpected created machine: %+v", created)
	}

	// Duplicate name returns 409 name_taken.
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "dev-box", Agents: protocol.AllAgents()}, manageKeyRes.Token, &errEnv)
	if resp.StatusCode != http.StatusConflict || errEnv.Error.Code != protocol.ErrNameTaken {
		t.Fatalf("expected 409 name_taken, got %d %+v", resp.StatusCode, errEnv)
	}

	// Reissue one-time enrollment token.
	var reissued protocol.MachineTokenResponse
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/dev-box/token", nil, manageKeyRes.Token, &reissued)
	if resp.StatusCode != http.StatusOK || reissued.Token == "" || reissued.Token == created.Token {
		t.Fatalf("expected fresh token, got %d %+v", resp.StatusCode, reissued)
	}

	// Offline machine direct command returns 409 machine_offline.
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/dev-box/commands", protocol.RunMachineCommandRequest{
		Command: "echo offline",
	}, runKeyRes.Token, &errEnv)
	if resp.StatusCode != http.StatusConflict || errEnv.Error.Code != protocol.ErrMachineOffline {
		t.Fatalf("expected 409 machine_offline, got %d %+v", resp.StatusCode, errEnv)
	}

	// Manage-only key cannot run direct commands (403 forbidden).
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/dev-box/commands", protocol.RunMachineCommandRequest{
		Command: "echo forbidden",
	}, manageKeyRes.Token, &errEnv)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for manage-only command, got %d", resp.StatusCode)
	}

	// [MACH-003][MACH-006] Boot real Go acentric-machine daemon: enrolls with Ed25519 key, persists identity, connects WS!
	ld := rt.StartLoopbackDaemon(t, created.Machine.ID, reissued.Token)

	// Reusing the consumed one-time token MUST fail (401 unauthorized).
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/"+created.Machine.ID+"/enrol", protocol.EnrolMachineRequest{
		Token:     reissued.Token,
		PublicKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x02}, 32)),
	}, "", &errEnv)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 reusing consumed enrol token, got %d", resp.StatusCode)
	}

	// [MACH-006] Verify OS flock prevents a second daemon on the same StateDir & identity.json exists.
	if _, err := os.Stat(filepath.Join(ld.StateDir, "identity.json")); err != nil {
		t.Fatalf("expected persisted identity.json: %v", err)
	}
	if err := rt.TryStartDuplicateDaemon(ld.StateDir); err == nil {
		t.Fatalf("expected flock error when starting duplicate daemon on same StateDir")
	}

	// [MACH-002][MACH-003] Verify machine is now enrolled, online, and reports OS/Arch/Home/Hostname/Version/Current.
	var got protocol.Machine
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/machines/dev-box", nil, runKeyRes.Token, &got)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET machine by name: %d", resp.StatusCode)
	}
	if !got.Enrolled || !got.Online || got.OS == nil || got.Arch == nil || got.Home == nil || got.Hostname == nil || got.Version == nil || got.Current == nil || !*got.Current {
		t.Fatalf("expected complete online daemon metadata, got %+v", got)
	}

	// Rename machine via PATCH.
	newName := "dev-box-renamed"
	resp = rt.DoJSON(t, anon, http.MethodPatch, "/v1/machines/"+created.Machine.ID, protocol.UpdateMachineRequest{Name: &newName}, manageKeyRes.Token, &got)
	if resp.StatusCode != http.StatusOK || got.Name != newName {
		t.Fatalf("PATCH rename failed: %d %+v", resp.StatusCode, got)
	}

	// List machines with ?kind=connected & ?name= filters.
	var list protocol.MachineListResponse
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/machines?kind=connected&name="+newName, nil, manageKeyRes.Token, &list)
	if resp.StatusCode != http.StatusOK || len(list.Items) != 1 || list.Items[0].ID != created.Machine.ID {
		t.Fatalf("expected 1 filtered machine, got %d %+v", resp.StatusCode, list)
	}

	// [MACH-004] Direct command execution, log file on disk, list, get, and stop.
	workDir := t.TempDir()
	var cmdRes protocol.MachineCommand
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/"+newName+"/commands", protocol.RunMachineCommandRequest{
		Command: "echo hello-direct-cmd && pwd",
		Cwd:     workDir,
	}, runKeyRes.Token, &cmdRes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run direct command: %d", resp.StatusCode)
	}
	if cmdRes.ID != "c1" || cmdRes.Status != "exited" || cmdRes.Exit == nil || *cmdRes.Exit != 0 || !strings.Contains(cmdRes.Tail, "hello-direct-cmd") || cmdRes.Log == "" {
		t.Fatalf("unexpected direct command result: %+v", cmdRes)
	}
	logBytes, err := os.ReadFile(cmdRes.Log)
	if err != nil || !strings.Contains(string(logBytes), "hello-direct-cmd") {
		t.Fatalf("expected full command log on disk at %q, err=%v content=%q", cmdRes.Log, err, string(logBytes))
	}

	var cmdList protocol.MachineCommandListResponse
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/machines/"+newName+"/commands", nil, runKeyRes.Token, &cmdList)
	if resp.StatusCode != http.StatusOK || len(cmdList.Items) != 1 || cmdList.Items[0].ID != "c1" {
		t.Fatalf("list commands: %d %+v", resp.StatusCode, cmdList)
	}
	var cmdGet protocol.MachineCommand
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/machines/"+newName+"/commands/c1", nil, runKeyRes.Token, &cmdGet)
	if resp.StatusCode != http.StatusOK || cmdGet.ID != "c1" {
		t.Fatalf("get command c1: %d %+v", resp.StatusCode, cmdGet)
	}

	// Verify stopping a long-running direct command terminates its process group promptly.
	var stopDone sync.WaitGroup
	stopDone.Add(1)
	go func() {
		defer stopDone.Done()
		var slow protocol.MachineCommand
		_ = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/"+newName+"/commands", protocol.RunMachineCommandRequest{
			Command: "sleep 30",
			Timeout: 30,
		}, runKeyRes.Token, &slow)
	}()
	// Wait briefly until c2 appears in command list, then stop it.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var l protocol.MachineCommandListResponse
		rt.DoJSON(t, anon, http.MethodGet, "/v1/machines/"+newName+"/commands", nil, runKeyRes.Token, &l)
		if len(l.Items) >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	var stoppedCmd protocol.MachineCommand
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/"+newName+"/commands/c2/stop", nil, runKeyRes.Token, &stoppedCmd)
	if resp.StatusCode != http.StatusOK || stoppedCmd.Status != "stopped" {
		t.Fatalf("stop command c2: %d %+v", resp.StatusCode, stoppedCmd)
	}
	stopDone.Wait()

	// [MACH-005] Direct chunked file write & read (with offset + x-file-size header).
	targetFile := filepath.Join(workDir, "nested", "hello.bin")
	var wr protocol.MachineFileWriteResponse
	resp = rt.PutRaw(t, anon, "/v1/machines/"+newName+"/files?path="+url.QueryEscape(targetFile)+"&from=0", []byte("hello "), runKeyRes.Token, &wr)
	if resp.StatusCode != http.StatusOK || wr.Size != 6 {
		t.Fatalf("PUT file chunk 1: %d %+v", resp.StatusCode, wr)
	}
	resp = rt.PutRaw(t, anon, "/v1/machines/"+newName+"/files?path="+url.QueryEscape(targetFile)+"&from=6", []byte("world!"), runKeyRes.Token, &wr)
	if resp.StatusCode != http.StatusOK || wr.Size != 12 {
		t.Fatalf("PUT file chunk 2: %d %+v", resp.StatusCode, wr)
	}
	resp, gotBytes := rt.GetRaw(t, anon, "/v1/machines/"+newName+"/files?path="+url.QueryEscape(targetFile)+"&from=6&max=6", runKeyRes.Token)
	if resp.StatusCode != http.StatusOK || string(gotBytes) != "world!" || resp.Header.Get("x-file-size") != "12" {
		t.Fatalf("GET file chunk: status=%d size=%q body=%q", resp.StatusCode, resp.Header.Get("x-file-size"), string(gotBytes))
	}

	// [MACH-003] Disconnect daemon -> machine transitions to online: false.
	ld.Stop()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rt.DoJSON(t, anon, http.MethodGet, "/v1/machines/"+created.Machine.ID, nil, manageKeyRes.Token, &got)
		if !got.Online {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got.Online {
		t.Fatalf("expected machine online:false after daemon disconnect")
	}

	// Connected machine rejects /start and /stop with 409 conflict.
	resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/machines/"+created.Machine.ID+"/stop", nil, manageKeyRes.Token, &errEnv)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 stopping connected machine, got %d", resp.StatusCode)
	}

	// [MACH-002] Delete machine.
	resp = rt.DoJSON(t, anon, http.MethodDelete, "/v1/machines/"+created.Machine.ID, nil, manageKeyRes.Token, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 delete machine, got %d", resp.StatusCode)
	}
}

func TestMachineActorBashShowToolsCLIAndIsolateFileBridge(t *testing.T) {
	harness.Spec(t, "MACH-005")
	harness.Spec(t, "MACH-007")
	harness.Spec(t, "MACH-008")
	harness.Spec(t, "HAR-015")
	harness.Spec(t, "HAR-017")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	// Add fake LLM account.
	var acc protocol.Account
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", &acc)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create account: %d", resp.StatusCode)
	}

	// Start a real loopback HTTP MCP server that asserts its sealed Authorization header!
	var gotMCPAuth string
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMCPAuth = r.Header.Get("Authorization")
		var rpc struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		switch rpc.Method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "ticket_lookup",
							"description": "Look up a support ticket by ID",
							"inputSchema": map[string]any{"type": "object"},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(rpc.Params, &p)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("ticket=%v", p.Arguments["id"])},
					},
				},
			})
		}
	}))
	defer mcpSrv.Close()

	// Create and connect a real acentric-machine daemon.
	var created protocol.MachineTokenResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "worker-box", Agents: protocol.AllAgents()}, "", &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create machine: %d", resp.StatusCode)
	}
	rt.StartLoopbackDaemon(t, created.Machine.ID, created.Token)

	// Register a machine:true agent with:
	// - one direct tool (`sync_note`) that exercises `ctx.machine.write` + `ctx.machine.read`!
	// - one `codemode: true` tool (`vault_sign`) that reads sealed `ctx.secrets.SIGNING_KEY` on the engine!
	// - `mcp: true` so `tools servers|search|describe|call` is enabled inside bash!
	agentCode := "// machine-agent-v1"
	rt.RegisterMachineBundle(
		agentCode,
		protocol.AgentDefinition{
			Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
			Machine:      true,
			MCP:          true,
			Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Use bash and tools CLI."},
			Secrets:      []string{"SIGNING_KEY"},
			Tools: []protocol.AgentToolDef{
				{Name: "sync_note", Description: "Write and read a file via ctx.machine", Schema: map[string]any{"type": "object"}},
				{Name: "vault_sign", Description: "Sign payload using sealed engine secret", Codemode: true, Schema: map[string]any{"type": "object"}},
			},
			Inputs: []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
		},
		func(name string, args json.RawMessage, secretFn func(string) (string, bool, error), fileFn func(protocol.MachineFileRequest) (*protocol.MachineFilePart, error)) protocol.CallOutcome {
			switch name {
			case "vault_sign":
				sec, ok, _ := secretFn("SIGNING_KEY")
				if !ok {
					return protocol.CallOutcome{OK: false, Error: &protocol.CallError{Name: "Error", Message: "missing SIGNING_KEY"}}
				}
				var p struct {
					Data string `json:"data"`
				}
				_ = json.Unmarshal(args, &p)
				out, _ := json.Marshal(map[string]string{"signed": p.Data + ":" + sec})
				return protocol.CallOutcome{OK: true, Value: out}
			case "sync_note":
				payload := []byte("bridged-from-isolate")
				if _, err := fileFn(protocol.MachineFileRequest{
					Op: "write", Path: "bridge.txt", From: 0, Data: base64.StdEncoding.EncodeToString(payload),
				}); err != nil {
					return protocol.CallOutcome{OK: false, Error: &protocol.CallError{Name: "Error", Message: err.Error()}}
				}
				part, err := fileFn(protocol.MachineFileRequest{Op: "read", Path: "bridge.txt", From: 0, Size: 1024})
				if err != nil {
					return protocol.CallOutcome{OK: false, Error: &protocol.CallError{Name: "Error", Message: err.Error()}}
				}
				decoded, _ := base64.StdEncoding.DecodeString(part.Data)
				out, _ := json.Marshal("bridge-ok:" + string(decoded))
				return protocol.CallOutcome{OK: true, Value: out}
			default:
				return protocol.CallOutcome{OK: false, Error: &protocol.CallError{Name: "Error", Message: "unknown tool"}}
			}
		},
	)

	var depRes protocol.DeployResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "mach-agent", Code: agentCode, Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	}, "", &depRes)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("deploy agent: %d", resp.StatusCode)
	}

	workDir := t.TempDir()
	// Write a real 1x1 PNG inside workDir so bash can `show chart.png`!
	if err := os.WriteFile(filepath.Join(workDir, "chart.png"), minimalValidPNG, 0o644); err != nil {
		t.Fatalf("write chart.png: %v", err)
	}

	// Create actor with sealed machine.env, sealed SIGNING_KEY, and sealed MCP server!
	mcpDesc := "Support tickets"
	var actRes protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/mach-agent/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		Machine: &protocol.CreateActorMachine{
			ID:  created.Machine.ID,
			Cwd: workDir,
			Env: map[string]string{"APP_STAGE": "staging-42"},
		},
		Secrets: map[string]string{"SIGNING_KEY": "TOP-SECRET-SIGNER"},
		MCPs: map[string]protocol.UpsertMCPRequest{
			"helpdesk": {
				URL:         mcpSrv.URL,
				Description: &mcpDesc,
				Headers:     map[string]string{"Authorization": "Bearer MCP-SEALED-TOKEN"},
			},
		},
	}, "", &actRes)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create machine actor: %d", resp.StatusCode)
	}
	actorID := actRes.Actor.ID

	// Script a multi-step turn that exercises:
	// 1. `bash` checking sealed machine.env, writing to $ACTOR_DIR, running `show chart.png`,
	//    verifying secrets are NOT in bash env, calling `tools servers`, `tools search ticket`,
	//    `tools describe vault_sign`, `tools call vault_sign`, and `tools call mcp__helpdesk__ticket_lookup --out $ACTOR_DIR/mcp.json`!
	// 2. Second `bash` reading back `$ACTOR_DIR/state.txt` and `$ACTOR_DIR/mcp.json` (proving persistence!).
	// 3. Direct agent tool `sync_note` exercising `ctx.machine.write` + `ctx.machine.read`!
	// 4. Final assistant reply.
	cmd1 := strings.Join([]string{
		`set -e`,
		`echo "STAGE=$APP_STAGE"`,
		`echo "LEAK_SECRET=${SIGNING_KEY:-NONE}"`,
		`echo "persisted-value" > "$ACTOR_DIR/state.txt"`,
		`show chart.png`,
		`echo "SERVERS=$(tools servers)"`,
		`echo "SEARCH=$(tools search ticket)"`,
		`echo "DESC=$(tools describe vault_sign)"`,
		`echo "VAULT=$(tools call vault_sign '{"data":"hello"}')"`,
		`OUTPATH=$(tools call mcp__helpdesk__ticket_lookup '{"id":"T-99"}' --out "$ACTOR_DIR/mcp.json")`,
		`echo "OUTPATH=$OUTPATH"`,
	}, "\n")
	cmd1Args, _ := json.Marshal(map[string]any{"command": cmd1})
	cmd2Args, _ := json.Marshal(map[string]any{"command": `echo "READ_BACK=$(cat "$ACTOR_DIR/state.txt")|$(cat "$ACTOR_DIR/mcp.json")"`})

	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "tc_1", Name: "bash", Arguments: cmd1Args},
	)
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "tc_2", Name: "bash", Arguments: cmd2Args},
		protocol.ToolCall{ID: "tc_3", Name: "sync_note", Arguments: json.RawMessage(`{}`)},
	)
	rt.EnqueueFakeReply("fake", "All machine checks complete.")

	// Trigger turn.
	var inpRes protocol.SendInputResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "message", Payload: json.RawMessage(`{"text":"Run diagnostics"}`),
	}, "", &inpRes)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send input: %d", resp.StatusCode)
	}
	rt.WaitActorIdle(t, actorID)

	// [HAR-015] Assert `bash` was offered and `code` was NEVER offered!
	reqs := rt.FakeProviderRequests("fake")
	if len(reqs) < 3 {
		t.Fatalf("expected at least 3 model calls, got %d", len(reqs))
	}
	if !slices.Contains(reqs[0].ToolNames, "bash") {
		t.Fatalf("expected bash tool offered, got %v", reqs[0].ToolNames)
	}
	if slices.Contains(reqs[0].ToolNames, "code") {
		t.Fatalf("machine:true actor must NEVER be offered code tool, got %v", reqs[0].ToolNames)
	}
	if slices.Contains(reqs[0].ToolNames, "vault_sign") {
		t.Fatalf("codemode:true tool must NOT be offered as direct LLM tool, got %v", reqs[0].ToolNames)
	}

	// Inspect persisted messages to verify tool outputs & secret isolation!
	var msgs protocol.MessageListResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/actors/"+actorID+"/messages", nil, "", &msgs)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list messages: %d", resp.StatusCode)
	}
	var toolTexts []string
	for _, m := range msgs.Items {
		if m.Role == "tool" {
			var tm struct {
				Text    string `json:"text"`
				IsError bool   `json:"isError"`
			}
			_ = json.Unmarshal(m.Data, &tm)
			if tm.IsError {
				t.Fatalf("unexpected tool error: %s", tm.Text)
			}
			toolTexts = append(toolTexts, tm.Text)
		}
	}
	allTools := strings.Join(toolTexts, "\n---\n")
	for _, want := range []string{
		"STAGE=staging-42",
		"LEAK_SECRET=NONE",
		`"name":"helpdesk"`,
		"mcp__helpdesk__ticket_lookup",
		`"name":"vault_sign"`,
		`"signed":"hello:TOP-SECRET-SIGNER"`,
		"READ_BACK=persisted-value|",
		"ticket=T-99",
		"bridge-ok:bridged-from-isolate",
	} {
		if !strings.Contains(allTools, want) {
			t.Fatalf("expected %q in tool outputs, got:\n%s", want, allTools)
		}
	}

	// Verify MCP server received the sealed Authorization header on the engine!
	if gotMCPAuth != "Bearer MCP-SEALED-TOKEN" {
		t.Fatalf("expected sealed MCP Authorization header, got %q", gotMCPAuth)
	}

	// [HAR-015][MACH-007] Verify tasks b1 and b2 exist and `show chart.png` persisted a downloadable actor blob!
	var taskDetail protocol.TaskDetail
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/actors/"+actorID+"/tasks/b1", nil, "", &taskDetail)
	if resp.StatusCode != http.StatusOK || taskDetail.Kind != protocol.TaskBash || taskDetail.Status != protocol.TaskDone {
		t.Fatalf("expected task b1 done, got %d %+v", resp.StatusCode, taskDetail)
	}
	var b1Res struct {
		Exit   int `json:"exit"`
		Images []struct {
			Path      string `json:"path"`
			Digest    string `json:"digest"`
			MediaType string `json:"mediaType"`
		} `json:"images"`
	}
	if err := json.Unmarshal(taskDetail.Result, &b1Res); err != nil || len(b1Res.Images) != 1 {
		t.Fatalf("expected 1 persisted shown image in b1 result, err=%v raw=%s", err, string(taskDetail.Result))
	}
	if b1Res.Images[0].MediaType != "image/png" || b1Res.Images[0].Digest == "" {
		t.Fatalf("unexpected shown image metadata: %+v", b1Res.Images[0])
	}
	resp, blobBytes := rt.GetRaw(t, rt.Client, "/v1/actors/"+actorID+"/blobs/"+b1Res.Images[0].Digest, "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(blobBytes, minimalValidPNG) {
		t.Fatalf("expected downloadable PNG actor blob, status=%d len=%d", resp.StatusCode, len(blobBytes))
	}
}

func TestScheduledBashChecksQuietWakeAndFailureCeiling(t *testing.T) {
	harness.Spec(t, "HAR-016")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	var acc protocol.Account
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", &acc)

	var created protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "sched-box", Agents: protocol.AllAgents()}, "", &created)
	rt.StartLoopbackDaemon(t, created.Machine.ID, created.Token)

	agentCode := "// sched-bash-agent"
	rt.RegisterMachineBundle(agentCode, protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Machine:      true,
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Watch files via scheduled bash."},
		Inputs:       []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
	}, nil)
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "sched-agent", Code: agentCode, Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	}, "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("deploy sched-agent: %d", resp.StatusCode)
	}

	workDir := t.TempDir()
	var actRes protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/sched-agent/actors", protocol.CreateActorRequest{
		Model:   protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
		Machine: &protocol.CreateActorMachine{ID: created.Machine.ID, Cwd: workDir},
	}, "", &actRes)
	actorID := actRes.Actor.ID

	// Schedule 3 bash checks:
	// 1. quiet-check (cron every minute): exits 0 with empty stdout unless trigger.txt exists.
	// 2. fail-check (cron every minute): exits 1 with stderr every run (must tolerate 2 errors, fail & wake on 3rd!).
	quietArgs, _ := json.Marshal(map[string]any{
		"bash":  `if [ -f trigger.txt ]; then cat trigger.txt; fi`,
		"cron":  map[string]any{"expression": "* * * * *"},
		"label": "quiet-check",
	})
	failArgs, _ := json.Marshal(map[string]any{
		"bash":  `echo "disk-err" >&2; exit 1`,
		"cron":  map[string]any{"expression": "* * * * *"},
		"label": "fail-check",
	})
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "s1", Name: "schedule", Arguments: quietArgs},
		protocol.ToolCall{ID: "s2", Name: "schedule", Arguments: failArgs},
	)
	rt.EnqueueFakeReply("fake", "Scheduled both bash checks.")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "message", Payload: json.RawMessage(`{"text":"Start monitors"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	baselineReqs := len(rt.FakeProviderRequests("fake"))

	// Tick 1: quiet-check exits 0 + empty stdout -> quiet; fail-check fails #1 (<3) -> quiet!
	rt.Advance(time.Minute)
	rt.TickSchedules(t)
	rt.WaitActorIdle(t, actorID)
	if got := len(rt.FakeProviderRequests("fake")); got != baselineReqs {
		t.Fatalf("expected 0 wakes on quiet + 1st cron failure, got %d new calls", got-baselineReqs)
	}

	// Tick 2: quiet-check still quiet; fail-check fails #2 (<3) -> still quiet!
	rt.Advance(time.Minute)
	rt.TickSchedules(t)
	rt.WaitActorIdle(t, actorID)
	if got := len(rt.FakeProviderRequests("fake")); got != baselineReqs {
		t.Fatalf("expected 0 wakes on 2nd cron failure, got %d new calls", got-baselineReqs)
	}

	// Tick 3: fail-check hits 3rd consecutive failure -> MUST stop (failed) and wake actor with notice!
	rt.EnqueueFakeReply("fake", "Noted fail-check failure.")
	rt.Advance(time.Minute)
	rt.TickSchedules(t)
	rt.WaitActorIdle(t, actorID)
	if got := len(rt.FakeProviderRequests("fake")); got != baselineReqs+1 {
		t.Fatalf("expected wake on 3rd consecutive bash cron failure, got %d new calls", got-baselineReqs)
	}

	// Now create trigger.txt so quiet-check prints non-empty stdout and wakes actor!
	if err := os.WriteFile(filepath.Join(workDir, "trigger.txt"), []byte("ALERT-9000"), 0o644); err != nil {
		t.Fatalf("write trigger.txt: %v", err)
	}
	rt.EnqueueFakeReply("fake", "Handled ALERT-9000.")
	rt.Advance(time.Minute)
	rt.TickSchedules(t)
	rt.WaitActorIdle(t, actorID)
	if got := len(rt.FakeProviderRequests("fake")); got != baselineReqs+2 {
		t.Fatalf("expected wake on non-empty bash stdout, got %d new calls", got-baselineReqs)
	}

	// Verify fail-check task status is `failed` with consecutiveErrors == 3 and alert notice persisted.
	var tasks protocol.TaskListResponse
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/actors/"+actorID+"/tasks", nil, "", &tasks)
	var failTask *protocol.Task
	for i := range tasks.Items {
		if tasks.Items[i].Label == "fail-check" {
			failTask = &tasks.Items[i]
		}
	}
	if failTask == nil || failTask.Status != protocol.TaskFailed || failTask.ConsecutiveErrors != 3 {
		t.Fatalf("expected fail-check failed with 3 consecutiveErrors, got %+v", failTask)
	}

	var msgs protocol.MessageListResponse
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/actors/"+actorID+"/messages", nil, "", &msgs)
	rawMsgs, _ := json.Marshal(msgs.Items)
	if !strings.Contains(string(rawMsgs), "ALERT-9000") || !strings.Contains(string(rawMsgs), "disk-err") {
		t.Fatalf("expected both ALERT-9000 and disk-err notices in history, got: %s", string(rawMsgs))
	}
}

func TestSandboxProvidersAccountsTemplatesAutoWakeAndIdleSleep(t *testing.T) {
	harness.Spec(t, "MACH-009")
	harness.Spec(t, "MACH-010")
	harness.Spec(t, "MACH-011")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")
	rt.EnableAutoSandboxDaemons(t)

	// [MACH-009] Sandbox provider catalog.
	var provList protocol.SandboxProviderListResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/sandbox-providers", nil, "", &provList)
	if resp.StatusCode != http.StatusOK || len(provList.Items) < 2 {
		t.Fatalf("expected boat + fake-cloud sandbox providers, got %d %+v", resp.StatusCode, provList)
	}
	var fakeSpec protocol.SandboxProvider
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/sandbox-providers/fake-cloud", nil, "", &fakeSpec)
	if resp.StatusCode != http.StatusOK || fakeSpec.Idle != protocol.SandboxIdleEngine || fakeSpec.DefaultSize != "small" {
		t.Fatalf("unexpected fake-cloud provider spec: %d %+v", resp.StatusCode, fakeSpec)
	}

	// Bad API key rejected by WhoAmI (502 sandbox_provider_error).
	var errEnv protocol.ErrorEnvelope
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "fake-cloud", Name: "bad-acct", APIKey: "wrong-key",
	}, "", &errEnv)
	if resp.StatusCode != http.StatusBadGateway || errEnv.Error.Code != protocol.ErrSandboxProviderError {
		t.Fatalf("expected 502 sandbox_provider_error for bad key, got %d %+v", resp.StatusCode, errEnv)
	}

	// Valid account created: WhoAmI label populated, API key sealed (never returned), base template auto-built!
	var sbAcc protocol.SandboxAccount
	rt.HandOutLinuxProgram()
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "fake-cloud", Name: "acme-cloud", APIKey: "sb-valid-key",
	}, "", &sbAcc)
	if resp.StatusCode != http.StatusCreated || sbAcc.Account == nil || *sbAcc.Account != "org:acme-sandboxes" {
		t.Fatalf("unexpected sandbox account: %d %+v", resp.StatusCode, sbAcc)
	}

	// [MACH-010] The base template is built in the background, and a custom script template is
	// answered while it builds (202 Accepted).
	if base := rt.WaitSandboxTemplate(t, "acme-cloud", "base"); base.Status != "ready" || !base.Base {
		t.Fatalf("expected the base template to be built, got %+v", base)
	}
	var tplList protocol.SandboxTemplateListResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/sandbox-accounts/acme-cloud/templates", nil, "", &tplList)
	if resp.StatusCode != http.StatusOK || len(tplList.Items) != 1 || !tplList.Items[0].Base || tplList.Items[0].Status != "ready" {
		t.Fatalf("expected auto-built ready base template, got %d %+v", resp.StatusCode, tplList)
	}
	// A template is made by its script: one without is refused.
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/acme-cloud/templates", map[string]any{"name": "no-script"}, "", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for a template without a script, got %d", resp.StatusCode)
	}
	if got := rt.WaitSandboxTemplate(t, "acme-cloud", "base"); got.Script != "" {
		t.Fatalf("expected the base template to have no script, got %+v", got)
	}
	var customTpl protocol.SandboxTemplate
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/acme-cloud/templates", protocol.CreateSandboxTemplateRequest{
		Name:   "python-ml",
		Script: "apt-get install -y python3",
	}, "", &customTpl)
	if resp.StatusCode != http.StatusAccepted || customTpl.Status != "building" || customTpl.Base {
		t.Fatalf("expected 202 custom template building, got %d %+v", resp.StatusCode, customTpl)
	}
	if built := rt.WaitSandboxTemplate(t, "acme-cloud", "python-ml"); built.Status != "ready" || built.ProviderTemplateID == nil || built.Script != "apt-get install -y python3" {
		t.Fatalf("expected the custom template to be built, got %+v", built)
	}

	// [MACH-009] Account cannot be deleted while custom template exists (409 conflict).
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sandbox-accounts/acme-cloud", nil, "", &errEnv)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 deleting account with custom template, got %d", resp.StatusCode)
	}

	// [MACH-011] Provision a sandbox using the custom template and wait for its daemon to come online.
	var sbMachine protocol.Machine
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
		Agents:             protocol.AllAgents(),
		Account:            "acme-cloud",
		Name:               "sb-alpha",
		Template:           "python-ml",
		Size:               "small",
		IdleTimeoutSeconds: 600,
		Wait:               seconds(10),
	}, "", &sbMachine)
	if resp.StatusCode != http.StatusCreated || sbMachine.Kind != protocol.MachineSandbox || !sbMachine.Online || sbMachine.Sandbox == nil || sbMachine.Sandbox.State != protocol.SandboxRunning {
		t.Fatalf("expected online running sandbox, got %d %+v", resp.StatusCode, sbMachine)
	}

	// Sandboxes cannot issue connected-machine tokens (409 conflict).
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/sb-alpha/token", nil, "", &errEnv)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 issuing token for sandbox, got %d", resp.StatusCode)
	}

	// Explicit stop transitions sandbox to stopped + offline.
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/sb-alpha/stop", nil, "", &sbMachine)
	if resp.StatusCode != http.StatusOK || sbMachine.Online || sbMachine.Sandbox.State != protocol.SandboxStopped {
		t.Fatalf("expected stopped offline sandbox, got %d %+v", resp.StatusCode, sbMachine)
	}

	// [MACH-011] Coalesced transparent auto-wake: 3 concurrent commands against the stopped sandbox
	// MUST coalesce into a SINGLE provider Start() call and ALL 3 must succeed!
	startsBefore, _, _ := rt.FakeSandboxStats()
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var c protocol.MachineCommand
			r := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/sb-alpha/commands", protocol.RunMachineCommandRequest{
				Command: fmt.Sprintf("echo wake-%d", idx),
			}, "", &c)
			if r.StatusCode != http.StatusOK || c.Exit == nil || *c.Exit != 0 || !strings.Contains(c.Tail, fmt.Sprintf("wake-%d", idx)) {
				errs <- fmt.Errorf("cmd %d failed: status=%d res=%+v", idx, r.StatusCode, c)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	startsAfter, _, _ := rt.FakeSandboxStats()
	if startsAfter-startsBefore != 1 {
		t.Fatalf("expected exactly 1 coalesced provider Start call for 3 concurrent commands, got %d", startsAfter-startsBefore)
	}

	// [MACH-011] Idle sleep sweep for `idle: "engine"` sandbox after advancing clock past idleTimeoutSeconds (600s).
	rt.Advance(601 * time.Second)
	rt.SweepIdleSandboxes(t)

	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/sb-alpha", nil, "", &sbMachine)
	if resp.StatusCode != http.StatusOK || sbMachine.Online || sbMachine.Sandbox.State != protocol.SandboxStopped {
		t.Fatalf("expected idle sweep to stop sandbox, got %d %+v", resp.StatusCode, sbMachine)
	}

	// Explicit start wakes sandbox back up!
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/sb-alpha/start", protocol.StartSandboxRequest{Wait: 10}, "", &sbMachine)
	if resp.StatusCode != http.StatusOK || !sbMachine.Online || sbMachine.Sandbox.State != protocol.SandboxRunning {
		t.Fatalf("expected explicit start to wake sandbox, got %d %+v", resp.StatusCode, sbMachine)
	}

	// Account still cannot be deleted while sandbox exists (409 conflict).
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sandbox-accounts/acme-cloud", nil, "", &errEnv)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 deleting account with active sandbox, got %d", resp.StatusCode)
	}

	// Clean up: delete sandbox -> delete custom template -> delete account!
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/machines/sb-alpha", nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete sandbox: %d", resp.StatusCode)
	}
	_, _, deletes := rt.FakeSandboxStats()
	if deletes != 1 {
		t.Fatalf("expected provider Delete called once, got %d", deletes)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sandbox-accounts/acme-cloud/templates/python-ml", nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete custom template: %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sandbox-accounts/acme-cloud", nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete sandbox account: %d", resp.StatusCode)
	}
}

// A sandbox's daemon may enrol and connect while the engine is still making the sandbox: neither
// what the daemon wrote of its machine, nor what the engine wrote once the provider answered, is
// lost, and the sandbox stops and starts as any other.
func TestSandboxWhoseDaemonConnectsWhileItIsMade(t *testing.T) {
	harness.Spec(t, "MACH-011")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")
	rt.EnableAutoSandboxDaemonsConnectedAtCreate(t)

	rt.HandOutLinuxProgram()
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "fake-cloud", Name: "early-cloud", APIKey: "sb-valid-key",
	}, "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected the sandbox account to be added, got %d", resp.StatusCode)
	}
	if base := rt.WaitSandboxTemplate(t, "early-cloud", "base"); base.Status != "ready" {
		t.Fatalf("expected the base template to be built, got %+v", base)
	}

	var sb protocol.Machine
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
		Agents:  protocol.AllAgents(),
		Account: "early-cloud", Name: "sb-early", Size: "small", Wait: seconds(10),
	}, "", &sb)
	if resp.StatusCode != http.StatusCreated || !sb.Enrolled || !sb.Online || sb.Sandbox == nil || sb.Sandbox.State != protocol.SandboxRunning {
		t.Fatalf("expected an enrolled, online, running sandbox, got %d %+v", resp.StatusCode, sb)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/sb-early", nil, "", &sb)
	if resp.StatusCode != http.StatusOK || !sb.Enrolled || sb.Sandbox == nil || sb.Sandbox.State != protocol.SandboxRunning {
		t.Fatalf("expected the sandbox kept as enrolled and running, got %d %+v", resp.StatusCode, sb)
	}

	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/sb-early/stop", nil, "", &sb)
	if resp.StatusCode != http.StatusOK || sb.Online || sb.Sandbox.State != protocol.SandboxStopped {
		t.Fatalf("expected a stopped, offline sandbox, got %d %+v", resp.StatusCode, sb)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/sb-early/start", protocol.StartSandboxRequest{Wait: 10}, "", &sb)
	if resp.StatusCode != http.StatusOK || sb.Sandbox.State != protocol.SandboxRunning {
		t.Fatalf("expected the sandbox started again, got %d %+v", resp.StatusCode, sb)
	}
	if _, stops, _ := rt.FakeSandboxStats(); stops != 1 {
		t.Fatalf("expected the provider to be asked to stop it once, got %d", stops)
	}
}

// seconds is a number of seconds to give where a request takes it as optional.
func seconds(n int) *int { return &n }
