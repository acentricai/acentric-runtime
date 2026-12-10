package machines_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestMachineActorBashShowToolsCLIAndIsolateFileBridge(t *testing.T) {
	t.Run("`show` gives the model images", func(t *testing.T) {
		t.Run("`tools` calls the agent's tools through the engine", func(t *testing.T) {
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
				`HEREDOC_OUT=$(tools call vault_sign <<'EOF'`,
				`{"data":"don't break $APP_STAGE"}`,
				`EOF`,
				`)`,
				`echo "HEREDOC=$HEREDOC_OUT"`,
				`printf '%s' '{"data":"from-in-file"}' > "$ACTOR_DIR/in.json"`,
				`echo "INFILE=$(tools call vault_sign --in "$ACTOR_DIR/in.json")"`,
				`BATCH_OUT=$(tools batch <<'EOF'`,
				`[{"name":"vault_sign","args":{"data":"b1"}},{"name":"mcp__helpdesk__ticket_lookup","args":{"id":"T-BATCH"}}]`,
				`EOF`,
				`)`,
				`echo "BATCH=$BATCH_OUT"`,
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
				`HEREDOC={"signed":"don't break $APP_STAGE:TOP-SECRET-SIGNER"}`,
				`INFILE={"signed":"from-in-file:TOP-SECRET-SIGNER"}`,
				`"signed":"b1:TOP-SECRET-SIGNER"`,
				`ticket=T-BATCH`,
				"READ_BACK=persisted-value|",
				"ticket=T-99",
				"bridge-ok:bridged-from-isolate",
			} {
				if !strings.Contains(allTools, want) {
					t.Fatalf("expected %q in tool outputs, got:\n%s", want, allTools)
				}
			}

			t.Run("GET /v1/machines/{machine}/files", func(t *testing.T) {
				t.Run("An actor's `ctx.machine.read` and `write` are the same reads and writes", func(t *testing.T) {
					// What the agent's tool wrote and read back with ctx.machine is the file the API reads:
					// a path the tool gave from the actor's folder on the machine.
					resp, body := rt.GetRaw(t, rt.Client, "/v1/machines/worker-box/files?path="+workDir+"/bridge.txt", "")
					if resp.StatusCode != http.StatusOK || string(body) != "bridged-from-isolate" {
						t.Fatalf("the file ctx.machine wrote: %d %q", resp.StatusCode, body)
					}
				})
			})

			// Verify MCP server received the sealed Authorization header on the engine!
			if gotMCPAuth != "Bearer MCP-SEALED-TOKEN" {
				t.Fatalf("expected sealed MCP Authorization header, got %q", gotMCPAuth)
			}

			// [HAR-015]Verify tasks b1 and b2 exist and `show chart.png` persisted a downloadable actor blob!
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
		})
	})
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

// A sandbox's daemon may enrol and connect while the engine is still making the sandbox: neither
// what the daemon wrote of its machine, nor what the engine wrote once the provider answered, is
// lost, and the sandbox stops and starts as any other.
func TestSandboxWhoseDaemonConnectsWhileItIsMade(t *testing.T) {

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
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/sb-early/start", nil, "", &sb)
	if resp.StatusCode != http.StatusOK || sb.Sandbox.State != protocol.SandboxRunning {
		t.Fatalf("expected the sandbox started again, got %d %+v", resp.StatusCode, sb)
	}
	if _, stops, _ := rt.FakeSandboxStats(); stops != 1 {
		t.Fatalf("expected the provider to be asked to stop it once, got %d", stops)
	}
}

// TestReenrolDisconnectsPreviousMachineDaemon verifies that rotating a connected machine's
// enrollment token and enrolling a new public key immediately evicts the previously connected
// daemon so a revoked key cannot keep executing commands.
func TestReenrolDisconnectsPreviousMachineDaemon(t *testing.T) {
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	var created protocol.MachineTokenResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{
		Name:   "rotate-box",
		Agents: protocol.AllAgents(),
	}, "", &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create machine: %d", resp.StatusCode)
	}
	rt.StartLoopbackDaemon(t, created.Machine.ID, created.Token)

	var rotated protocol.MachineTokenResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+created.Machine.ID+"/token", nil, "", &rotated)
	if resp.StatusCode != http.StatusOK || rotated.Token == "" {
		t.Fatalf("rotate token: status=%d resp=%+v", resp.StatusCode, rotated)
	}

	pub2, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	resp = rt.DoJSON(t, rt.NewClient(t), http.MethodPost, "/v1/machines/"+created.Machine.ID+"/enrol", protocol.EnrolMachineRequest{
		Token:     rotated.Token,
		PublicKey: base64.StdEncoding.EncodeToString(pub2),
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-enrol: %d", resp.StatusCode)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var m protocol.Machine
		rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/"+created.Machine.ID, nil, "", &m)
		if !m.Online {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected old daemon connection to be disconnected after re-enrol")
}

// seconds is a number of seconds to give where a request takes it as optional.
func seconds(n int) *int { return &n }
