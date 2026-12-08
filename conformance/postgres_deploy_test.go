package conformance_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestPostgresStoreFullRuntimeParity(t *testing.T) {
	harness.Spec(t, "SRV-031")

	// 1. Invalid / empty DSN must fail cleanly without panicking.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := harness.OpenPostgresProbe(ctx, ""); err == nil {
		t.Fatalf("expected error opening postgres with empty DSN")
	}
	if err := harness.OpenPostgresProbe(ctx, "postgres://invalid:invalid@127.0.0.1:1/nonexistent?sslmode=disable"); err == nil {
		t.Fatalf("expected error opening unreachable postgres DSN")
	}

	dsn, ok := harness.StartEphemeralPostgres(t)
	if !ok {
		t.Skip("local postgres binaries not available and ACENTRIC_TEST_POSTGRES_URL not set")
	}

	// 2. Concurrent multi-server startup against a fresh DB must serialize migrations safely via pg_advisory_lock.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mCtx, mCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer mCancel()
			if err := harness.OpenPostgresProbe(mCtx, dsn); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent postgres migration failed: %v", err)
	}

	// 3. Boot full Acentric runtime backed by real PostgreSQL + shared BlobDir.
	key1 := bytes.Repeat([]byte{0x31}, 32)
	key2 := bytes.Repeat([]byte{0x42}, 32)
	blobDir := t.TempDir()
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		PostgresDSN: dsn,
		BlobDir:     blobDir,
		MasterKey:   key1,
	})
	rt.SetupOwner(t, "pg-owner@example.com", "strong-password-1")

	// Auth sign-in + API key creation.
	var keyResp protocol.CreateKeyResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name:        "pg-ops-key",
		Scope:       protocol.KeyScope{Kind: protocol.ScopeEngine},
		Permissions: []protocol.Permission{protocol.PermOpsManage, protocol.PermAuditRead},
	}, "", &keyResp)
	if resp.StatusCode != http.StatusCreated || keyResp.Token == "" {
		t.Fatalf("POST /v1/keys on postgres failed: %d", resp.StatusCode)
	}

	// Accounts + SQLSTATE 23505 unique-conflict mapping (409 name_taken).
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "pg-default", APIKey: "valid-key",
	}, "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/accounts on postgres failed: %d", resp.StatusCode)
	}
	var errBody protocol.ErrorEnvelope
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "pg-default", APIKey: "valid-key",
	}, "", &errBody)
	if resp.StatusCode != http.StatusConflict || errBody.Error.Code != protocol.ErrNameTaken {
		t.Fatalf("expected 409 name_taken for duplicate account on postgres, got %d (%+v)", resp.StatusCode, errBody)
	}

	// Deploy agent, store agent secret & search settings, create named actor + test duplicate actor name (409).
	keep := 1 // a recent part this small leaves the first turn to compact
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake", Compaction: map[string]protocol.ModelCompaction{"fake-default": {RetainRecentTokens: &keep}}}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Postgres parity agent."},
		Secrets:      []string{"API_TOKEN"},
		Tools: []protocol.AgentToolDef{
			{Name: "echo_secret", Description: "Reads agent secret", Schema: map[string]any{"type": "object"}, RetrySafe: true},
		},
		Inputs: []protocol.AgentInputDef{
			{Type: "prompt", Schema: map[string]any{"type": "object"}},
		},
	}
	rt.RegisterScriptedBundle("// pg-agent", def, func(name string, args json.RawMessage, secretFn func(string) (string, bool, error)) protocol.CallOutcome {
		sec, ok, err := secretFn("API_TOKEN")
		if err != nil || !ok {
			return protocol.CallOutcome{OK: false, Kind: "error", Error: &protocol.CallError{Name: "SecretMissing", Message: "missing"}}
		}
		b, _ := json.Marshal("seen:" + sec)
		return protocol.CallOutcome{OK: true, Value: b}
	}, nil, nil)

	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "pg-agent", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.1.0"}, Code: "// pg-agent",
	}, "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/deployments on postgres failed: %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/agents/pg-agent/secrets/API_TOKEN", protocol.SetSecretRequest{Value: "pg-secret-99"}, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT agent secret on postgres failed: %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/settings/search", protocol.UpdateSearchSettingsRequest{
		Provider: "tavily", APIKey: "pg-tavily-secret",
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT search settings on postgres failed: %d", resp.StatusCode)
	}

	actorName := "worker-alpha"
	var created protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/pg-agent/actors", protocol.CreateActorRequest{
		Name:  &actorName,
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &created)
	if resp.StatusCode != http.StatusCreated || created.Actor.ID == "" {
		t.Fatalf("POST /v1/agents/pg-agent/actors on postgres failed: %d", resp.StatusCode)
	}

	// Duplicate actor name on same agent must map Postgres unique constraint -> 409 name_taken.
	errBody = protocol.ErrorEnvelope{}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/pg-agent/actors", protocol.CreateActorRequest{
		Name:  &actorName,
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &errBody)
	if resp.StatusCode != http.StatusConflict || errBody.Error.Code != protocol.ErrNameTaken {
		t.Fatalf("expected 409 name_taken for duplicate actor name on postgres, got %d (%+v)", resp.StatusCode, errBody)
	}

	// Run a real tool-calling model turn on Postgres (exercises messages, inputs, pending_tool_calls, usage_calls, audit_events).
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "pg_tc_1", Name: "echo_secret", Arguments: json.RawMessage(`{}`)})
	rt.EnqueueFakeReply("fake", "Postgres turn completed cleanly.")

	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "prompt", Payload: json.RawMessage(`{"text":"hello postgres"}`),
	}, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /v1/actors/%s/inputs failed: %d", created.Actor.ID, resp.StatusCode)
	}

	rt.WaitActorIdle(t, created.Actor.ID)
	var actor protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.Status != protocol.ActorIdle || actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected completed turn on postgres, got status=%s lastTurn=%+v", actor.Status, actor.LastTurn)
	}

	var msgs protocol.MessageListResponse
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/actors/"+created.Actor.ID+"/messages", nil, "", &msgs)
	foundReply := false
	for _, m := range msgs.Items {
		if m.Role == "assistant" && strings.Contains(string(m.Data), "Postgres turn completed cleanly.") {
			foundReply = true
		}
	}
	if !foundReply {
		t.Fatalf("expected assistant reply persisted in postgres, got %+v", msgs.Items)
	}

	// A compaction and the actor's reasoning watermark are kept on Postgres ([HAR-013], [HAR-023]).
	rt.EnqueueFakeReply("fake", "Postgres summary.")
	var compacted protocol.CompactResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/compact", nil, "", &compacted)
	if resp.StatusCode != http.StatusOK || !compacted.Compacted {
		t.Fatalf("compact on postgres: %d %+v", resp.StatusCode, compacted)
	}
	var comps protocol.CompactionListResponse
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID+"/compactions", &comps)
	if len(comps.Items) != 1 || !strings.Contains(string(comps.Items[0].Replacement[0]), "Postgres summary.") {
		t.Fatalf("expected the compaction stored on postgres, got %+v", comps.Items)
	}
	rt.EnqueueFakeReply("fake", "After the compaction.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "prompt", Payload: json.RawMessage(`{"text":"again"}`),
	}, "", nil)
	rt.WaitActorIdle(t, created.Actor.ID)
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected a turn after the compaction on postgres, got %+v", actor.LastTurn)
	}

	// Verify usage, audit, and stats endpoints over PostgreSQL.
	var usage protocol.UsageReport
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/usage", nil, "", &usage)
	if resp.StatusCode != http.StatusOK || usage.Totals.Calls < 2 {
		t.Fatalf("expected >=2 usage calls recorded in postgres, got %d %+v", resp.StatusCode, usage)
	}

	var stats protocol.EngineStats
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/stats", nil, "", &stats)
	if resp.StatusCode != http.StatusOK || stats.Actors.Total < 1 {
		t.Fatalf("GET /v1/stats on postgres failed: %d %+v", resp.StatusCode, stats)
	}

	// Verify retention sweep runs cleanly on Postgres without invoking SQLite PRAGMAs.
	rt.Advance(48 * time.Hour)
	sweepRes := rt.SweepRetention(t, harness.RetentionPolicy{
		AuditTTL: 24 * time.Hour,
		UsageTTL: 24 * time.Hour,
	})
	if sweepRes.AuditEvents == 0 || sweepRes.UsageCalls == 0 {
		t.Fatalf("expected retention sweep to prune old postgres audit/usage rows, got %+v", sweepRes)
	}

	// 4. Atomic multi-key ResealAll on PostgreSQL (key1 -> key2), then boot a second server with ONLY key2!
	oldSealer, err := harness.NewSealer(key1)
	if err != nil {
		t.Fatalf("new key1 sealer: %v", err)
	}
	newSealer, err := harness.NewSealer(key2)
	if err != nil {
		t.Fatalf("new key2 sealer: %v", err)
	}
	rotated, err := rt.ResealStore(oldSealer, newSealer)
	if err != nil || rotated < 3 {
		t.Fatalf("expected >=3 resealed rows in postgres (account + agent secret + search), got %d err=%v", rotated, err)
	}

	rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{
		PostgresDSN: dsn,
		BlobDir:     blobDir,
		MasterKey:   key2,
	})
	// Sign in as the existing owner persisted in Postgres and verify sealed data decrypts under key2.
	resp = rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "pg-owner@example.com", Password: "strong-password-1",
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sign-in on restarted postgres server failed: %d", resp.StatusCode)
	}
	var searchCfg protocol.SearchSettings
	resp = rt2.DoJSON(t, rt2.Client, http.MethodGet, "/v1/settings/search", nil, "", &searchCfg)
	if resp.StatusCode != http.StatusOK || searchCfg.Provider == nil || *searchCfg.Provider != "tavily" || searchCfg.Source != "api" {
		t.Fatalf("expected search settings persisted after postgres reseal, got %d %+v", resp.StatusCode, searchCfg)
	}
	// Run a follow-up turn on rt2 (which ONLY has key2) to prove both the resealed account key and agent secret decrypt cleanly!
	rt2.RegisterScriptedBundle("// pg-agent", def, func(name string, args json.RawMessage, secretFn func(string) (string, bool, error)) protocol.CallOutcome {
		sec, ok, err := secretFn("API_TOKEN")
		if err != nil || !ok || sec != "pg-secret-99" {
			return protocol.CallOutcome{OK: false, Kind: "error", Error: &protocol.CallError{Name: "SecretMismatch", Message: "bad secret"}}
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"decrypted-under-key2"`)}
	}, nil, nil)
	rt2.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "pg_tc_2", Name: "echo_secret", Arguments: json.RawMessage(`{}`)})
	rt2.EnqueueFakeReply("fake", "Resealed key2 verified.")
	resp = rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "prompt", Payload: json.RawMessage(`{"text":"after reseal"}`),
	}, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST input after postgres reseal failed: %d", resp.StatusCode)
	}
	rt2.WaitActorIdle(t, created.Actor.ID)
	rt2.GetJSON(t, "/v1/actors/"+created.Actor.ID, &actor)
	if actor.LastTurn == nil || actor.LastTurn.End != "ok" {
		t.Fatalf("expected completed turn under key2 after postgres reseal, got %+v", actor.LastTurn)
	}
}

func TestServerPostgresFlagsAndSubscriptionGuard(t *testing.T) {
	harness.Spec(t, "SRV-032")

	serverBin := harness.ServerBinaryPath(t)

	// 1. --storage-backend=postgres + --enable-chatgpt must fail fast ([PROV-015] + [SRV-032]).
	cmd := exec.Command(serverBin,
		"serve",
		"--storage-backend=postgres",
		"--database-url=postgres://127.0.0.1:1/test?sslmode=disable",
		"--enable-chatgpt",
		"--data-dir="+t.TempDir(),
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit when combining --storage-backend=postgres with --enable-chatgpt")
	}
	if !strings.Contains(strings.ToLower(string(out)), "sqlite") || !strings.Contains(strings.ToLower(string(out)), "chatgpt") {
		t.Fatalf("expected subscription-guard error message, got: %s", string(out))
	}

	// 2. Auto-detection of postgres:// in ACENTRIC_DATABASE_URL + --enable-claude must also fail fast!
	cmd = exec.Command(serverBin,
		"serve",
		"--enable-claude",
		"--data-dir="+t.TempDir(),
	)
	cmd.Env = append(os.Environ(), "ACENTRIC_DATABASE_URL=postgresql://127.0.0.1:1/test?sslmode=disable")
	out, err = cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit when combining ACENTRIC_DATABASE_URL=postgresql:// with --enable-claude")
	}
	if !strings.Contains(strings.ToLower(string(out)), "sqlite") || !strings.Contains(strings.ToLower(string(out)), "claude") {
		t.Fatalf("expected subscription-guard error message for Claude, got: %s", string(out))
	}

	// 3. --storage-backend=postgres without --database-url must fail fast with a clear error.
	cmd = exec.Command(serverBin,
		"serve",
		"--storage-backend=postgres",
		"--data-dir="+t.TempDir(),
	)
	cmd.Env = filterEnv(os.Environ(), "ACENTRIC_DATABASE_URL")
	out, err = cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit when --storage-backend=postgres omits --database-url")
	}
	if !strings.Contains(strings.ToLower(string(out)), "database url") && !strings.Contains(string(out), "database-url") {
		t.Fatalf("expected database-url guidance error, got: %s", string(out))
	}

	// 4. End-to-end `acentric-server reseal --storage-backend=postgres` CLI subcommand against live PostgreSQL.
	dsn, ok := harness.StartEphemeralPostgres(t)
	if !ok {
		return
	}
	dataDir := t.TempDir()
	key1 := bytes.Repeat([]byte{0x61}, 32)
	key2 := bytes.Repeat([]byte{0x72}, 32)
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		PostgresDSN: dsn,
		MasterKey:   key1,
	})
	rt.SetupOwner(t, "pg-cli@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/settings/search", protocol.UpdateSearchSettingsRequest{
		Provider: "tavily", APIKey: "pg-cli-secret",
	}, "", nil)

	resealCmd := exec.Command(serverBin,
		"reseal",
		"--storage-backend=postgres",
		"--database-url="+dsn,
		"--data-dir="+dataDir,
	)
	resealCmd.Env = append(filterEnv(os.Environ(), "ACENTRIC_DATABASE_URL"), "ACENTRIC_SECRET_KEY="+hex.EncodeToString(key2), "ACENTRIC_SECRET_KEYS_OLD="+hex.EncodeToString(key1))
	if out, err := resealCmd.CombinedOutput(); err != nil {
		t.Fatalf("acentric-server reseal on postgres failed: %v\n%s", err, string(out))
	}

	// Restart runtime on same Postgres DB using ONLY key2 to verify secrets decrypted cleanly.
	rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{
		PostgresDSN: dsn,
		MasterKey:   key2,
	})
	resp := rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
		Email: "pg-cli@example.com", Password: "strong-password-1",
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sign-in after postgres CLI reseal failed: %d", resp.StatusCode)
	}
	var sc protocol.SearchSettings
	resp = rt2.DoJSON(t, rt2.Client, http.MethodGet, "/v1/settings/search", nil, "", &sc)
	if resp.StatusCode != http.StatusOK || sc.Provider == nil || *sc.Provider != "tavily" || sc.Source != "api" {
		t.Fatalf("expected search settings accessible after postgres CLI reseal, got %d %+v", resp.StatusCode, sc)
	}
}

func TestDeploymentTemplatesAndPackaging(t *testing.T) {
	harness.Spec(t, "SRV-033")

	checks := map[string][]string{
		"../.dockerignore":                                 {".git", "*.db"},
		"../Dockerfile":                                    {"HEALTHCHECK", "acentric-server", "acentric-machine", "CGO_ENABLED=0", "WORKERD_VERSION=1.20261110.1", "/usr/local/bin/workerd", "darwin/arm64", "TARGETARCH"},
		"../deploy/compose/docker-compose.yml":             {"ACENTRIC_METRICS_ADDR", "caddy", "updater", "ghcr.io/acentricai/acentric-runtime:"},
		"../deploy/compose/docker-compose.postgres.yml":    {"ACENTRIC_STORAGE_BACKEND: postgres", "ACENTRIC_DATABASE_URL", "postgres:", "ghcr.io/acentricai/acentric-runtime:"},
		"../deploy/compose/Caddyfile":                      {"reverse_proxy", "flush_interval -1"},
		"../deploy/compose/updater.sh":                     {"$dir/request", "updating", "image=ghcr.io/acentricai/acentric-runtime"},
		"../deploy/compose/.env.example":                   {"ACENTRIC_PUBLIC_URL", "POSTGRES_PASSWORD"},
		"../deploy/systemd/acentric-server.service":        {"ACENTRIC_UPDATER_DIR", "EnvironmentFile"},
		"../deploy/systemd/acentric.env.example":           {"ACENTRIC_METRICS_PORT", "ACENTRIC_STORAGE_BACKEND", "ACENTRIC_SECRET_KEYS_OLD"},
		"../deploy/systemd/Caddyfile":                      {"reverse_proxy 127.0.0.1:4000"},
		"../deploy/kubernetes/base/namespace.yaml":         {"kind: Namespace"},
		"../deploy/kubernetes/base/service.yaml":           {"kind: Service"},
		"../deploy/kubernetes/base/statefulset.yaml":       {"kind: StatefulSet", "path: /health/live", "path: /health,", "ghcr.io/acentricai/acentric-runtime:"},
		"../deploy/kubernetes/base/kustomization.yaml":     {"statefulset.yaml"},
		"../deploy/kubernetes/postgres/deployment.yaml":    {"ACENTRIC_STORAGE_BACKEND", "ACENTRIC_DATABASE_URL", "replicas: 1", "type: Recreate", "ghcr.io/acentricai/acentric-runtime:"},
		"../.github/workflows/release.yml":                 {"docker/build-push-action", "linux/amd64,linux/arm64", "ghcr.io/acentricai/acentric-runtime", "packages: write"},
		"../deploy/kubernetes/postgres/kustomization.yaml": {"deployment.yaml"},
		"../deploy/kubernetes/ingress/ingress.yaml":        {"kind: Ingress", "proxy-buffering"},
		"../deploy/kubernetes/ingress/kustomization.yaml":  {"ingress.yaml"},
		"../deploy/README.md":                              {"docker-compose.postgres.yml", "reseal"},
		"../deploy/compose/README.md":                      {"restore -", "before-upgrade"},
		"../deploy/compose/test.sh":                        {"SSL_CERT_FILE", "restore"},
		"../deploy/systemd/README.md":                      {"LoadCredential", "restore"},
		"../deploy/systemd/test.sh":                        {"/proc/$pid/environ", "restore"},
		"../deploy/kubernetes/README.md":                   {"restore", "before-upgrade"},
		"../deploy/kubernetes/test.sh":                     {"kubectl", "restore"},
		"../deploy/kubernetes/gateway/httproute.yaml":      {"kind: HTTPRoute"},
		"../deploy/kubernetes/postgres/blobs.yaml":         {"kind: PersistentVolumeClaim"},
		"../deploy/terraform/aws/main.tf":                  {"aws_instance", "acentric-server.service"},
		"../deploy/terraform/aws/user-data.sh.tftpl":       {"SHA256SUMS.txt", "systemctl enable --now acentric-server", "/var/lib/acentric-backups"},
		"../deploy/terraform/aws/.terraform.lock.hcl":      {"hashicorp/aws"},
		"../deploy/terraform/aws/README.md":                {"restore", "setup_token"},
		"../deploy/terraform/aws/test.sh":                  {"terraform", "destroy"},
		"../deploy/anthropic-stand-in.js":                  {"9998"},
		"../scripts/upgrade-test.sh":                       {"before-upgrade", "made by a newer version"},
		"../.github/workflows/recipes.yml":                 {"deploy/compose/test.sh", "deploy/kubernetes/test.sh", "deploy/systemd/test.sh", "-lockfile=readonly", "scripts/upgrade-test.sh"},
	}

	// No manifest runs the original engine's image, and none runs more than one server.
	for _, rel := range []string{"../deploy/compose/docker-compose.yml", "../deploy/compose/docker-compose.postgres.yml", "../deploy/compose/updater.sh", "../deploy/kubernetes/base/statefulset.yaml", "../deploy/kubernetes/postgres/deployment.yaml"} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("missing deployment template %s: %v", rel, err)
		}
		if strings.Contains(string(raw), "acentricai/acentric-server") {
			t.Fatalf("deployment template %s runs the original engine's image", rel)
		}
		if strings.Contains(string(raw), "replicas:") && !strings.Contains(string(raw), "replicas: 1") {
			t.Fatalf("deployment template %s runs more than one server", rel)
		}
	}

	for rel, needles := range checks {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("missing deployment template %s: %v", rel, err)
		}
		text := string(raw)
		for _, needle := range needles {
			if !strings.Contains(text, needle) {
				t.Fatalf("deployment template %s missing expected content %q", rel, needle)
			}
		}
	}

	// Shell scripts must carry executable permission bits.
	for _, script := range []string{"../deploy/compose/updater.sh", "../deploy/sandbox/boot"} {
		fi, err := os.Stat(script)
		if err != nil {
			t.Fatalf("stat %s: %v", script, err)
		}
		if fi.Mode()&0o111 == 0 {
			t.Fatalf("expected executable bit on %s, mode=%v", script, fi.Mode())
		}
	}

	// Boat sandbox boot assets must stay in exact byte-for-byte parity with sandbox.BoatBootScript and sandbox.BoatSystemdUnit.
	wantBoot, wantUnit := harness.BoatBootAssets()
	gotBoot, err := os.ReadFile("../deploy/sandbox/boot")
	if err != nil {
		t.Fatalf("read deploy/sandbox/boot: %v", err)
	}
	if string(gotBoot) != wantBoot {
		t.Fatalf("deploy/sandbox/boot drifted from sandbox.BoatBootScript:\ngot:\n%s\nwant:\n%s", string(gotBoot), wantBoot)
	}
	gotUnit, err := os.ReadFile("../deploy/sandbox/acentric-machine.service")
	if err != nil {
		t.Fatalf("read deploy/sandbox/acentric-machine.service: %v", err)
	}
	if string(gotUnit) != wantUnit {
		t.Fatalf("deploy/sandbox/acentric-machine.service drifted from sandbox.BoatSystemdUnit:\ngot:\n%s\nwant:\n%s", string(gotUnit), wantUnit)
	}
}

func filterEnv(env []string, dropKey string) []string {
	prefix := dropKey + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}
