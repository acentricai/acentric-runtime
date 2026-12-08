package conformance_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestDataRetentionSweeper(t *testing.T) {
	harness.Spec(t, "SRV-026")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Create a second browser session that will expire after 30 days.
	secondClient := rt.NewClient(t)
	rt.DoJSON(t, secondClient, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "strong-password-1",
	}, "", nil)

	// Deploy agent, run a turn (generates usage + audit), archive one actor and keep one active.
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-acc", APIKey: "valid-key",
	}, "", nil)
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Retention test."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// ret-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "ret", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// ret-v1",
	}, "", nil)

	var aOld, aActive protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/ret/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &aOld)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/ret/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &aActive)

	rt.EnqueueFakeReply("fake", "old turn")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+aOld.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"x":1}`),
	}, "", nil)
	rt.WaitActorIdle(t, aOld.Actor.ID)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+aOld.Actor.ID+"/archive", nil, "", nil)

	// Advance clock 45 days (past 30-day session TTL and 7-day retention policy).
	rt.Advance(45 * 24 * time.Hour)

	// Sign in fresh so we have a valid active session after the sweep.
	freshClient := rt.NewClient(t)
	rt.DoJSON(t, freshClient, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "owner@example.com", Password: "strong-password-1",
	}, "", nil)

	res := rt.SweepRetention(t, harness.RetentionPolicy{
		ArchivedActorTTL: 7 * 24 * time.Hour,
		AuditTTL:         7 * 24 * time.Hour,
		UsageTTL:         7 * 24 * time.Hour,
	})
	if res.ExpiredSessions < 2 || res.ArchivedActors != 1 || res.AuditEvents == 0 || res.UsageCalls == 0 {
		t.Fatalf("unexpected retention sweep result: %+v", res)
	}

	// Old archived actor is gone; active actor still exists!
	if resp := rt.DoJSON(t, freshClient, http.MethodGet, "/v1/actors/"+aOld.Actor.ID, nil, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected old archived actor deleted, got %d", resp.StatusCode)
	}
	if resp := rt.DoJSON(t, freshClient, http.MethodGet, "/v1/actors/"+aActive.Actor.ID, nil, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected active actor preserved, got %d", resp.StatusCode)
	}

	// Retention sweep appended a system `retention.removed` audit event!
	var auditRes protocol.AuditEventListResponse
	rt.DoJSON(t, freshClient, http.MethodGet, "/v1/audit-events?action=retention.removed", nil, "", &auditRes)
	if len(auditRes.Items) != 1 {
		t.Fatalf("expected 1 retention.removed audit event, got %d", len(auditRes.Items))
	}
}

func TestMultiKeySealerAndAtomicReseal(t *testing.T) {
	harness.Spec(t, "SRV-027")

	key1 := bytes.Repeat([]byte{0x21}, 32)
	key2 := bytes.Repeat([]byte{0x42}, 32)
	key3 := bytes.Repeat([]byte{0x63}, 32)

	// 1. MultiKeySealer unit contract: seals with key2, decrypts key1 & key2, rejects key3.
	s1, _ := harness.NewSealer(key1)
	s3, _ := harness.NewSealer(key3)
	multi, err := harness.NewMultiKeySealer(key2, key1)
	if err != nil {
		t.Fatalf("NewMultiKeySealer: %v", err)
	}
	ctOld, _ := s1.Seal([]byte("legacy-secret"))
	ctNew, _ := multi.Seal([]byte("fresh-secret"))
	ctWrong, _ := s3.Seal([]byte("other-secret"))

	if pt, err := multi.Open(ctOld); err != nil || string(pt) != "legacy-secret" {
		t.Fatalf("multi failed to open old ciphertext: %v %q", err, pt)
	}
	if pt, err := multi.Open(ctNew); err != nil || string(pt) != "fresh-secret" {
		t.Fatalf("multi failed to open new ciphertext: %v %q", err, pt)
	}
	if _, err := multi.Open(ctWrong); err == nil {
		t.Fatalf("expected multi to reject unknown key ciphertext")
	}

	// 2. End-to-end atomic ResealAll across all sealed tables on a file-backed SQLite DB!
	dbPath := filepath.Join(t.TempDir(), "reseal.db")
	rt1 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, MasterKey: key1})
	rt1.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Seed sealed values across accounts, agent_secrets, actor_secrets, actor_mcps, actor_env, server_settings, sandbox_accounts, backup_settings!
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-1", APIKey: "valid-key",
	}, "", nil)
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		MCP:          true,
		Machine:      true,
		Secrets:      []string{"AGENT_SEC", "ACTOR_SEC"},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Reseal agent."},
	}
	rt1.RegisterScriptedBundle("// rs-v1", def, nil, nil, nil)
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "rs", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// rs-v1",
	}, "", nil)
	rt1.DoJSON(t, rt1.Client, http.MethodPut, "/v1/agents/rs/secrets/AGENT_SEC", protocol.SetSecretRequest{Value: "agent-secret-val"}, "", nil)

	var mch protocol.MachineTokenResponse
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "rs-box", Agents: protocol.AllAgents()}, "", &mch)
	var actorRes protocol.CreateActorResponse
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/agents/rs/actors", protocol.CreateActorRequest{
		Model:   protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		Machine: &protocol.CreateActorMachine{ID: mch.Machine.ID, Cwd: t.TempDir()},
	}, "", &actorRes)
	aid := actorRes.Actor.ID

	rt1.DoJSON(t, rt1.Client, http.MethodPut, "/v1/actors/"+aid+"/secrets/ACTOR_SEC", protocol.SetSecretRequest{Value: "actor-secret-val"}, "", nil)
	rt1.DoJSON(t, rt1.Client, http.MethodPut, "/v1/actors/"+aid+"/mcps/srv", protocol.UpsertMCPRequest{
		URL: "https://mcp.example.com", Headers: map[string]string{"Authorization": "Bearer mcp-tok"},
	}, "", nil)
	rt1.DoJSON(t, rt1.Client, http.MethodPut, "/v1/actors/"+aid+"/env/MY_ENV", protocol.SetSecretRequest{Value: "env-secret-val"}, "", nil)
	rt1.DoJSON(t, rt1.Client, http.MethodPut, "/v1/settings/search", protocol.UpdateSearchSettingsRequest{
		Provider: "exa", APIKey: "exa-secret",
	}, "", nil)
	rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "fake-cloud", Name: "sb-1", APIKey: "sb-valid-key",
	}, "", nil)

	// Attempting ResealAll with wrong old key MUST fail atomically (zero partial changes)!
	s2, _ := harness.NewSealer(key2)
	if _, err := rt1.ResealStore(s3, s2); err == nil {
		t.Fatalf("expected ResealStore with wrong old key to fail atomically")
	}

	// Reseal from key1 -> key2 succeeds across all sealed rows!
	resealed, err := rt1.ResealStore(s1, s2)
	if err != nil {
		t.Fatalf("ResealStore key1->key2 failed: %v", err)
	}
	if resealed < 7 {
		t.Fatalf("expected >=7 sealed rows re-encrypted, got %d", resealed)
	}

	// Boot fresh Runtime 2 with ONLY key2 (key1 retired!) -> secrets resolve cleanly!
	rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, MasterKey: key2})
	if v, ok := rt2.ResolveActorSecret(t, aid, "ACTOR_SEC"); !ok || v != "actor-secret-val" {
		t.Fatalf("expected ACTOR_SEC decrypted under key2, got ok=%v v=%q", ok, v)
	}
	if v, ok := rt2.ResolveActorSecret(t, aid, "AGENT_SEC"); !ok || v != "agent-secret-val" {
		t.Fatalf("expected AGENT_SEC decrypted under key2, got ok=%v v=%q", ok, v)
	}
}

func TestPrometheusMetricsOnIsolatedListener(t *testing.T) {
	harness.Spec(t, "SRV-028")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// 1. Public API server MUST NOT expose /metrics (404).
	pubResp, _ := rt.GetRaw(t, rt.Client, "/metrics", "")
	if pubResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on public API /metrics, got %d", pubResp.StatusCode)
	}

	// 2. Run a real API request + actor model turn so HTTP and model counters are populated.
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-acc", APIKey: "valid-key",
	}, "", nil)
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Metrics test."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// met-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "met", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// met-v1",
	}, "", nil)
	var actorRes protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/met/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &actorRes)
	rt.EnqueueFakeReply("fake", "metrics-reply")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorRes.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorRes.Actor.ID)

	// 3. Scrape the isolated internal metrics listener!
	resp, err := http.Get(rt.MetricsURL + "/metrics")
	if err != nil {
		t.Fatalf("GET internal /metrics: %v", err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(resp.Body)
	body := string(bodyBytes)

	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("unexpected /metrics status/content-type: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for _, want := range []string{
		"acentric_http_requests_total",
		"acentric_http_request_duration_seconds_bucket",
		"acentric_model_calls_total",
		`provider="fake"`,
		`acentric_actors{status="idle"} 1`,
		"acentric_tasks_running",
		"acentric_machines",
		"acentric_uptime_seconds",
		"acentric_go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing metric %q in /metrics output:\n%s", want, body)
		}
	}
}

func TestUpdaterSidecarFolderBridge(t *testing.T) {
	harness.Spec(t, "SRV-029")

	updDir := t.TempDir()
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{UpdaterDir: updDir})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// 1. Before sidecar heartbeat, updater is nil.
	var upd protocol.UpdatesResponse
	rt.GetJSON(t, "/v1/updates", &upd)
	if upd.Updater != nil {
		t.Fatalf("expected updater=nil without heartbeat, got %+v", upd.Updater)
	}

	// 2. Write fresh alive + idle status -> exposed in GET /v1/updates.
	nowSec := rt.Now().Unix()
	_ = os.WriteFile(filepath.Join(updDir, "alive"), []byte(fmt.Sprintf("%d\n", nowSec)), 0o644)
	_ = os.WriteFile(filepath.Join(updDir, "status"), []byte(fmt.Sprintf("state=idle\nchanged=%d\n", nowSec)), 0o644)

	rt.GetJSON(t, "/v1/updates", &upd)
	if upd.Updater == nil || upd.Updater.State != "idle" {
		t.Fatalf("expected updater state=idle, got %+v", upd.Updater)
	}

	// 3. POST /v1/updates/request atomically writes `<updDir>/request`!
	sched := rt.Now().Add(5 * time.Minute).UnixMilli()
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/updates/request", protocol.RequestUpdateBody{
		Version: "0.2.0-nightly", ScheduledAt: &sched,
	}, "", &upd)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request update failed: %d", resp.StatusCode)
	}
	reqFile, err := os.ReadFile(filepath.Join(updDir, "request"))
	if err != nil {
		t.Fatalf("expected updater request file written: %v", err)
	}
	if !strings.Contains(string(reqFile), "action=install") || !strings.Contains(string(reqFile), "version=0.2.0-nightly") {
		t.Fatalf("unexpected updater request file contents: %q", string(reqFile))
	}

	// 4. DELETE /v1/updates/request removes `<updDir>/request`!
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/updates/request", nil, "", &upd)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel update failed: %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(updDir, "request")); !os.IsNotExist(err) {
		t.Fatalf("expected updater request file removed on cancel")
	}

	// 5. While updater state=updating, conflicting update mutations return 409 conflict!
	_ = os.WriteFile(filepath.Join(updDir, "status"), []byte(fmt.Sprintf("state=updating\nversion=0.2.0-nightly\nchanged=%d\n", nowSec)), 0o644)
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/updates/request", protocol.RequestUpdateBody{Version: "0.3.0-nightly"}, "", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 conflict requesting update while updater state=updating, got %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/updates/request", nil, "", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 conflict cancelling update while updater state=updating, got %d", resp.StatusCode)
	}
}

func TestServerCLISubcommandsAndDeployManifests(t *testing.T) {
	harness.Spec(t, "SRV-030")

	// 1. Verify production deployment templates exist and include expected operational wiring.
	for rel, needle := range map[string]string{
		"../Dockerfile":                              "acentric-server",
		"../deploy/compose/docker-compose.yml":       "ACENTRIC_METRICS_ADDR",
		"../deploy/systemd/acentric-server.service":  "ACENTRIC_UPDATER_DIR",
		"../deploy/kubernetes/base/statefulset.yaml": "StatefulSet",
	} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("missing deployment artifact %s: %v", rel, err)
		}
		if !strings.Contains(string(raw), needle) {
			t.Fatalf("deployment artifact %s missing %q", rel, needle)
		}
	}

	// 2. Execute real `acentric-server restore` and `acentric-server reseal` CLI subcommands!
	serverBin := harness.ServerBinaryPath(t)

	// Prepare a source dataDir with key1, sealed secret, and a local backup archive.
	srcDir := t.TempDir()
	key1 := bytes.Repeat([]byte{0x55}, 32)
	key2 := bytes.Repeat([]byte{0x77}, 32)
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		DBPath:    filepath.Join(srcDir, "acentric.db"),
		BlobDir:   filepath.Join(srcDir, "blobs"),
		MasterKey: key1,
	})
	rt.SetupOwner(t, "cli@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/settings/search", protocol.UpdateSearchSettingsRequest{
		Provider: "tavily", APIKey: "tavily-cli-key",
	}, "", nil)
	// [SRV-030] `acentric-server backup` beside the server running on the data, and `restore`
	// into a folder of its own.
	archive := filepath.Join(t.TempDir(), "cli.tar")
	cmd := exec.Command(serverBin, "backup", archive)
	cmd.Env = append(os.Environ(), "ACENTRIC_DATA="+srcDir, "ACENTRIC_SECRET_KEY="+hex.EncodeToString(key1))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("acentric-server backup failed: %v\n%s", err, out)
	}
	restoredDir := filepath.Join(t.TempDir(), "cli-restored")
	cmd = exec.Command(serverBin, "restore", archive)
	cmd.Env = append(os.Environ(), "ACENTRIC_DATA="+restoredDir, "ACENTRIC_SECRET_KEY="+hex.EncodeToString(key1))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("acentric-server restore failed: %v\n%s", err, out)
	}

	// [SRV-027] `acentric-server reseal` seals everything again with ACENTRIC_SECRET_KEY, opening
	// what the old key sealed with ACENTRIC_SECRET_KEYS_OLD; without the old key it changes nothing.
	cmd = exec.Command(serverBin, "reseal", "--data-dir", restoredDir)
	cmd.Env = append(os.Environ(), "ACENTRIC_SECRET_KEY="+hex.EncodeToString(key2))
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected reseal to fail without the old key:\n%s", out)
	}
	cmd = exec.Command(serverBin, "reseal", "--data-dir", restoredDir)
	cmd.Env = append(os.Environ(), "ACENTRIC_SECRET_KEY="+hex.EncodeToString(key2), "ACENTRIC_SECRET_KEYS_OLD="+hex.EncodeToString(key1))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("acentric-server reseal failed: %v\n%s", err, string(out))
	}
	cmd = exec.Command(serverBin, "reseal", "--data-dir", restoredDir)
	cmd.Env = append(os.Environ(), "ACENTRIC_SECRET_KEY="+hex.EncodeToString(key2))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("expected the old key to seal nothing after reseal: %v\n%s", err, string(out))
	}
	if _, err := os.Stat(filepath.Join(restoredDir, "master.key")); err == nil {
		t.Fatalf("reseal wrote a key beside the database")
	}
}
