package conformance_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestUsageRecordingAggregationScopingAndSurvival(t *testing.T) {
	harness.Spec(t, "SRV-014")
	harness.Spec(t, "SRV-015")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	// Register default fake provider account.
	var acc protocol.Account
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", &acc)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create account: %d", resp.StatusCode)
	}

	// Deploy two agents: parent-agent (with subagent alias "worker") and worker-agent.
	workerCode := "// ops-worker-v1"
	rt.RegisterScriptedBundle(workerCode, protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Worker."},
		Inputs:       []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
	}, nil, nil, nil)
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "worker-agent", Code: workerCode, Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	}, "", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("deploy worker-agent: %d", resp.StatusCode)
	}

	parentCode := "// ops-parent-v1"
	keep := 1 // a recent part this small leaves the first turn to compact
	rt.RegisterScriptedBundle(parentCode, protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake", Compaction: map[string]protocol.ModelCompaction{"fake-default": {RetainRecentTokens: &keep}}}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Parent."},
		Inputs:       []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
		Subagents:    []protocol.AgentSubagentDef{{Alias: "worker", Agent: "worker-agent", Description: "Worker subagent"}},
	}, nil, nil, nil)
	var parentDep protocol.DeployResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "parent-agent", Code: parentCode, Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	}, "", &parentDep)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("deploy parent-agent: %d", resp.StatusCode)
	}

	// Create parent actor.
	var actRes protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/parent-agent/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &actRes)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create parent actor: %d", resp.StatusCode)
	}
	parentID := actRes.Actor.ID

	// Turn 1: parent spawns + messages subagent "w1", subagent answers, parent finishes.
	rt.EnqueueFakeReply("fake", "",
		protocol.ToolCall{ID: "sp1", Name: "spawn_agent", Arguments: json.RawMessage(`{"agent":"worker","name":"w1"}`)},
		protocol.ToolCall{ID: "ms1", Name: "message_agent", Arguments: json.RawMessage(`{"to":"w1","message":"do work"}`)},
	)
	rt.EnqueueFakeReply("fake", "Parent finished initial step.")
	rt.EnqueueFakeReply("fake", "Worker done.")

	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parentID+"/inputs", protocol.SendInputRequest{
		Type: "message", Payload: json.RawMessage(`{"text":"delegate"}`),
	}, "", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send input: %d", resp.StatusCode)
	}
	rt.WaitActorIdle(t, parentID)

	// Wait for subagent to finish too.
	var subs protocol.ActorListResponse
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/actors/"+parentID+"/subagents", nil, "", &subs)
	if len(subs.Items) != 1 {
		t.Fatalf("expected 1 subagent, got %d", len(subs.Items))
	}
	childID := subs.Items[0].ID
	rt.WaitActorIdle(t, childID)

	// Run a compaction call (kind: "compaction").
	rt.EnqueueFakeReply("fake", "Concise compacted summary.")
	var cmpRes protocol.CompactResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parentID+"/compact", nil, "", &cmpRes)
	if resp.StatusCode != http.StatusOK || !cmpRes.Compacted {
		t.Fatalf("compact parent: %d %+v", resp.StatusCode, cmpRes)
	}

	// Trigger a non-retryable failed model call (failed: true, failure: "invalid_request").
	rt.EnqueueFakeError("fake", protocol.FailureInvalidRequest, false, "bad prompt")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+parentID+"/inputs", protocol.SendInputRequest{
		Type: "message", Payload: json.RawMessage(`{"text":"fail now"}`),
	}, "", nil)
	rt.WaitActorIdle(t, parentID)

	// [SRV-014][SRV-015] Query aggregated usage grouped by kind & split by provider.
	var report protocol.UsageReport
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/usage?by=kind&split=provider", nil, "", &report)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/usage: %d", resp.StatusCode)
	}
	if report.Totals.Calls < 5 || report.Totals.FailedCalls != 1 || report.Totals.Cost == nil || *report.Totals.Cost <= 0 {
		t.Fatalf("unexpected usage totals: %+v", report.Totals)
	}
	if len(report.Groups) != 2 { // "compaction" and "turn"
		t.Fatalf("expected 2 kind groups (compaction, turn), got %+v", report.Groups)
	}

	// Verify day grouping with IANA timezone.
	var dayReport protocol.UsageReport
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/usage?by=day&tz=America/New_York", nil, "", &dayReport)
	if resp.StatusCode != http.StatusOK || len(dayReport.Groups) != 1 || dayReport.Groups[0].Key != "2026-12-07" {
		t.Fatalf("unexpected day report: %d %+v", resp.StatusCode, dayReport)
	}

	// Verify root grouping rolls subagent calls up under parentID!
	var rootReport protocol.UsageReport
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/usage?root="+parentID, nil, "", &rootReport)
	if resp.StatusCode != http.StatusOK || rootReport.Totals.Calls != report.Totals.Calls {
		t.Fatalf("expected root=%s to capture parent + child calls (%d), got %+v", parentID, report.Totals.Calls, rootReport.Totals)
	}

	// Verify paginated raw calls newest first (limit=2).
	var page1 protocol.UsageCallListResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/usage/calls?limit=2", nil, "", &page1)
	if resp.StatusCode != http.StatusOK || len(page1.Items) != 2 || page1.NextCursor == nil {
		t.Fatalf("page1 calls: %d len=%d next=%v", resp.StatusCode, len(page1.Items), page1.NextCursor)
	}
	// Newest call was the failed call!
	if !page1.Items[0].Failed || page1.Items[0].Failure == nil || *page1.Items[0].Failure != protocol.FailureInvalidRequest {
		t.Fatalf("expected newest usage call to be failed invalid_request, got %+v", page1.Items[0])
	}
	var page2 protocol.UsageCallListResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/usage/calls?limit=2&cursor="+*page1.NextCursor, nil, "", &page2)
	if resp.StatusCode != http.StatusOK || len(page2.Items) != 2 || page2.Items[0].ID == page1.Items[0].ID {
		t.Fatalf("page2 calls: %d %+v", resp.StatusCode, page2)
	}

	// Verify key scoping on usage endpoints:
	// - agent-scoped key for worker-agent can see worker-agent usage, gets 403 for parent-agent.
	// - actor-scoped key for parentID can read /v1/actors/{parentID}/usage & /v1/usage, gets 403 for another actor.
	// - engine key without usage:read gets 403.
	var workerKey, parentActorKey, noUsageKey protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "worker-usage", Scope: protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "worker-agent"}, Permissions: []protocol.Permission{protocol.PermUsageRead},
	}, "", &workerKey)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "parent-actor-usage", Scope: protocol.KeyScope{Kind: protocol.ScopeActor, Actor: parentID}, Permissions: []protocol.Permission{protocol.PermUsageRead},
	}, "", &parentActorKey)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "no-usage", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermActorsRead},
	}, "", &noUsageKey)

	anon := rt.NewClient(t)
	var scopedRep protocol.UsageReport
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/usage", nil, workerKey.Token, &scopedRep)
	if resp.StatusCode != http.StatusOK || scopedRep.Totals.Calls != 1 {
		t.Fatalf("expected worker-agent key to see 1 call, got %d %+v", resp.StatusCode, scopedRep)
	}
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/usage?agent=parent-agent", nil, workerKey.Token, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for worker-agent key querying parent-agent, got %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/actors/"+parentID+"/usage", nil, parentActorKey.Token, &scopedRep)
	if resp.StatusCode != http.StatusOK || scopedRep.Totals.Calls < 4 {
		t.Fatalf("expected parent actor usage >= 4 calls, got %d %+v", resp.StatusCode, scopedRep)
	}
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/usage", nil, noUsageKey.Token, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for engine key lacking usage:read, got %d", resp.StatusCode)
	}

	// [SRV-014] Delete actor and verify usage records survive deletion!
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/actors/"+parentID+"?force=true", nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete actor: %d", resp.StatusCode)
	}
	var afterDel protocol.UsageReport
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/actors/"+parentID+"/usage", nil, "", &afterDel)
	if resp.StatusCode != http.StatusOK || afterDel.Totals.Calls < 4 {
		t.Fatalf("expected usage to survive actor deletion, got %d %+v", resp.StatusCode, afterDel)
	}
}

func TestLiveEngineStatsAndAuditLog(t *testing.T) {
	harness.Spec(t, "SRV-016")
	harness.Spec(t, "SRV-017")
	harness.Spec(t, "SRV-018")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-default", APIKey: "valid-key",
	}, "", nil)

	code := "// stats-agent-v1"
	rt.RegisterScriptedBundle(code, protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Stats agent."},
		Secrets:      []string{"API_TOKEN"},
		Inputs:       []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
	}, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "stats-agent", Code: code, Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	}, "", nil)

	// Set a secret (verify audit records the secret NAME, NEVER the secret value!).
	rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/agents/stats-agent/secrets/API_TOKEN", protocol.SetSecretRequest{
		Value: "SUPER-SECRET-NEVER-LOG-ME",
	}, "", nil)

	// Create two actors (archive one), and schedule one running task on the active actor.
	var a1, a2 protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/stats-agent/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &a1)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/stats-agent/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningMedium},
	}, "", &a2)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+a2.Actor.ID+"/archive", nil, "", nil)

	schedArgs, _ := json.Marshal(map[string]any{"note": "ping later", "in": 3600})
	rt.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "t1", Name: "schedule", Arguments: schedArgs})
	rt.EnqueueFakeReply("fake", "Scheduled.")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+a1.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "message", Payload: json.RawMessage(`{"text":"schedule"}`),
	}, "", nil)
	rt.WaitActorIdle(t, a1.Actor.ID)

	// Connect one online machine.
	var mach protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "stats-box", Agents: protocol.AllAgents()}, "", &mach)
	rt.StartLoopbackDaemon(t, mach.Machine.ID, mach.Token)

	// Advance clock by 5s and check GET /v1/stats. The daemon is connected before the server
	// has it online: the stats are read once it does.
	rt.Advance(5 * time.Second)
	var stats protocol.EngineStats
	for deadline := time.Now().Add(10 * time.Second); ; {
		stats = protocol.EngineStats{}
		resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/stats", nil, "", &stats)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/stats: %d", resp.StatusCode)
		}
		if stats.Machines.Connected.Online == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stats.Actors.Total != 2 || stats.Actors.Idle != 1 || stats.Actors.Archived != 1 {
		t.Fatalf("unexpected actor counts: %+v", stats.Actors)
	}
	if len(stats.ByAgent) != 1 || stats.ByAgent[0].Agent != "stats-agent" || stats.ByAgent[0].Counts.Total != 2 {
		t.Fatalf("unexpected byAgent counts: %+v", stats.ByAgent)
	}
	if stats.Tasks.Schedule != 1 || stats.Tasks.Total != 1 {
		t.Fatalf("unexpected task counts: %+v", stats.Tasks)
	}
	if stats.Machines.Connected.Total != 1 || stats.Machines.Connected.Online != 1 {
		t.Fatalf("unexpected machine counts: %+v", stats.Machines)
	}
	if stats.UptimeMs < 5000 || stats.Version != protocol.Version {
		t.Fatalf("unexpected uptime/version: %+v", stats)
	}

	// Create an audit-only key and a key without audit:read/usage:read.
	var auditKey, deniedKey protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "auditor", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermAuditRead},
	}, "", &auditKey)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "no-ops", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermActorsRead},
	}, "", &deniedKey)

	anon := rt.NewClient(t)
	if r := rt.DoJSON(t, anon, http.MethodGet, "/v1/stats", nil, deniedKey.Token, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for /v1/stats without usage:read/ops:manage, got %d", r.StatusCode)
	}
	if r := rt.DoJSON(t, anon, http.MethodGet, "/v1/audit-events", nil, deniedKey.Token, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for /v1/audit-events without audit:read, got %d", r.StatusCode)
	}

	// [SRV-017][SRV-018] Query audit log using audit-only key, test filters & verify zero secret leaks!
	var events protocol.AuditEventListResponse
	resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/audit-events?limit=50", nil, auditKey.Token, &events)
	if resp.StatusCode != http.StatusOK || len(events.Items) < 5 {
		t.Fatalf("expected >=5 audit events, got %d len=%d", resp.StatusCode, len(events.Items))
	}
	rawEvents, _ := json.Marshal(events)
	if strings.Contains(string(rawEvents), "SUPER-SECRET-NEVER-LOG-ME") || strings.Contains(string(rawEvents), "valid-key") || strings.Contains(string(rawEvents), auditKey.Token) {
		t.Fatalf("audit log leaked raw secret/key material: %s", string(rawEvents))
	}

	// Filter by action=agent.secret.set.
	var secEvents protocol.AuditEventListResponse
	resp = rt.DoJSON(t, anon, http.MethodGet, "/v1/audit-events?action=agent.secret.set", nil, auditKey.Token, &secEvents)
	if resp.StatusCode != http.StatusOK || len(secEvents.Items) != 1 || secEvents.Items[0].Resource.Name != "stats-agent" {
		t.Fatalf("expected 1 agent.secret.set event, got %d %+v", resp.StatusCode, secEvents)
	}
}

func TestBackupsVerificationSnapshotAndS3Sealing(t *testing.T) {
	harness.Spec(t, "SRV-019")
	harness.Spec(t, "SRV-020")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")
	rt.EnableFakeS3Backups("s3-valid-secret-xyz")

	// Non-ops key is forbidden.
	var deniedKey protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "no-ops", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermActorsRead},
	}, "", &deniedKey)
	anon := rt.NewClient(t)
	if r := rt.DoJSON(t, anon, http.MethodGet, "/v1/backups/settings", nil, deniedKey.Token, nil); r.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for backup settings without ops:manage, got %d", r.StatusCode)
	}

	// Default settings: destination == "none"; POST /v1/backups returns 409 conflict.
	var cfg protocol.BackupSettings
	resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups/settings", nil, "", &cfg)
	if resp.StatusCode != http.StatusOK || cfg.Destination != "none" {
		t.Fatalf("expected default destination none, got %d %+v", resp.StatusCode, cfg)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/backups", nil, "", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 triggering backup with destination none, got %d", resp.StatusCode)
	}

	// [SRV-019] S3 verification rejects bad secret (422 provider_failed), accepts valid secret, seals & never returns it!
	var errEnv protocol.ErrorEnvelope
	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/backups/settings", protocol.UpdateBackupSettingsRequest{
		Destination: "s3",
		S3:          &protocol.BackupS3Config{Bucket: "acentric-bkp", Region: "us-east-1", AccessKeyID: "AKIA123", SecretAccessKey: "wrong-secret"},
	}, "", &errEnv)
	if resp.StatusCode != http.StatusUnprocessableEntity || errEnv.Error.Code != protocol.ErrProviderFailed {
		t.Fatalf("expected 422 provider_failed for bad s3 secret, got %d %+v", resp.StatusCode, errEnv)
	}

	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/backups/settings", protocol.UpdateBackupSettingsRequest{
		Destination: "s3",
		S3:          &protocol.BackupS3Config{Bucket: "acentric-bkp", Region: "us-east-1", AccessKeyID: "AKIA123", SecretAccessKey: "s3-valid-secret-xyz"},
		Cron:        "0 2 * * *",
		Retention:   7,
	}, "", &cfg)
	if resp.StatusCode != http.StatusOK || cfg.S3 == nil || !cfg.S3.HasSecretKey || cfg.S3.SecretAccessKey != "" {
		t.Fatalf("expected sealed s3 config with no secret returned, got %d %+v", resp.StatusCode, cfg)
	}

	// Switch to local directory destination and trigger a real SQLite snapshot + tar.gz backup!
	bkpDir := t.TempDir()
	resp = rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/backups/settings", protocol.UpdateBackupSettingsRequest{
		Destination: "local",
		Local:       &protocol.BackupLocalConfig{Dir: bkpDir},
		Cron:        "0 3 * * *",
		Retention:   14,
	}, "", &cfg)
	if resp.StatusCode != http.StatusOK || cfg.Destination != "local" || cfg.Local == nil || cfg.Local.Dir != bkpDir {
		t.Fatalf("PUT local backup settings: %d %+v", resp.StatusCode, cfg)
	}

	// [SRV-020] Trigger immediate backup -> 201 Backup + real valid tar.gz with manifest.json & acentric.db!
	var bkp protocol.Backup
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/backups", nil, "", &bkp)
	if resp.StatusCode != http.StatusCreated || bkp.Status != "ok" || bkp.SizeBytes <= 0 || bkp.SHA256 == "" {
		t.Fatalf("POST /v1/backups: %d %+v", resp.StatusCode, bkp)
	}
	rawArchive, err := os.ReadFile(bkp.Location)
	if err != nil {
		t.Fatalf("read backup archive %s: %v", bkp.Location, err)
	}
	sum := sha256.Sum256(rawArchive)
	if hex.EncodeToString(sum[:]) != bkp.SHA256 {
		t.Fatalf("backup archive SHA-256 mismatch")
	}
	gr, err := gzip.NewReader(bytes.NewReader(rawArchive))
	if err != nil {
		t.Fatalf("open gzip backup: %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	entries := map[string]int64{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar entry: %v", err)
		}
		entries[hdr.Name] = hdr.Size
	}
	if entries["manifest.json"] <= 0 || entries["acentric.db"] <= 0 {
		t.Fatalf("expected manifest.json and acentric.db inside backup tar.gz, got %+v", entries)
	}

	var bkpList protocol.BackupsResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/backups", nil, "", &bkpList)
	if resp.StatusCode != http.StatusOK || len(bkpList.Items) != 1 || bkpList.Last == nil || bkpList.Last.ID != bkp.ID {
		t.Fatalf("GET /v1/backups: %d %+v", resp.StatusCode, bkpList)
	}
}

func TestServerUpdatesMachineUpgradesAndTemplateRebuild(t *testing.T) {
	harness.Spec(t, "SRV-021")
	harness.Spec(t, "SRV-022")
	harness.Spec(t, "SRV-023")
	harness.Spec(t, "SRV-024")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	// [SRV-021] Server release discovery, caching, ?refresh=true, request & cancel.
	var upd protocol.UpdatesResponse
	resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/updates", nil, "", &upd)
	if resp.StatusCode != http.StatusOK || len(upd.Releases) != 2 || upd.Request != nil {
		t.Fatalf("GET /v1/updates: %d %+v", resp.StatusCode, upd)
	}
	if rt.ReleaseFeedFetchCount() != 1 {
		t.Fatalf("expected 1 feed fetch, got %d", rt.ReleaseFeedFetchCount())
	}
	// Cached call should not re-fetch.
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/updates", nil, "", &upd)
	if rt.ReleaseFeedFetchCount() != 1 {
		t.Fatalf("expected cached /v1/updates not to re-fetch, got %d", rt.ReleaseFeedFetchCount())
	}
	// Update feed and call ?refresh=true.
	rt.SetReleases([]protocol.ReleaseInfo{
		{Version: "0.4.0-nightly", Channel: protocol.Channel, Notes: "Fresh release", PublishedAt: rt.Now().UnixMilli()},
	})
	// Asked again when asked to, but not more than once a minute.
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/updates?refresh=true", nil, "", &upd)
	if rt.ReleaseFeedFetchCount() != 1 || len(upd.Releases) != 2 || upd.Check != "ok" {
		t.Fatalf("expected no re-fetch within a minute, got %d %+v", rt.ReleaseFeedFetchCount(), upd)
	}
	rt.Advance(time.Minute)
	resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/updates?refresh=true", nil, "", &upd)
	if resp.StatusCode != http.StatusOK || len(upd.Releases) != 1 || upd.Releases[0].Version != "0.4.0-nightly" || rt.ReleaseFeedFetchCount() != 2 {
		t.Fatalf("GET /v1/updates?refresh=true: %d %+v fetches=%d", resp.StatusCode, upd, rt.ReleaseFeedFetchCount())
	}

	// Unknown version returns 404; valid version schedules request; DELETE cancels it.
	if r := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/updates/request", protocol.RequestUpdateBody{Version: "9.9.9-missing"}, "", nil); r.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown release version, got %d", r.StatusCode)
	}
	schedAt := rt.Now().Add(time.Hour).UnixMilli()
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/updates/request", protocol.RequestUpdateBody{
		Version: "0.4.0-nightly", ScheduledAt: &schedAt,
	}, "", &upd)
	if resp.StatusCode != http.StatusOK || upd.Request == nil || upd.Request.Version != "0.4.0-nightly" || upd.Request.Status != "pending" {
		t.Fatalf("POST /v1/updates/request: %d %+v", resp.StatusCode, upd)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/updates/request", nil, "", &upd)
	if resp.StatusCode != http.StatusOK || upd.Request != nil {
		t.Fatalf("DELETE /v1/updates/request: %d %+v", resp.StatusCode, upd)
	}

	// [SRV-022] Bundled acentric-machine binary & .sha256 downloads.
	goos, goarch := harness.HostPlatform()
	payload := []byte("#!/bin/sh\necho upgraded-acentric-machine-binary\n")
	wantSHA := rt.BundleMachineBinary(goos, goarch, payload)

	resp, binBytes := rt.GetRaw(t, rt.NewClient(t), "/downloads/machine/"+goos+"/"+goarch+"/acentric-machine", "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(binBytes, payload) || resp.Header.Get("X-Content-SHA256") != wantSHA {
		t.Fatalf("GET binary download: status=%d sha=%q", resp.StatusCode, resp.Header.Get("X-Content-SHA256"))
	}
	resp, shaBytes := rt.GetRaw(t, rt.NewClient(t), "/downloads/machine/"+goos+"/"+goarch+"/acentric-machine.sha256", "")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(shaBytes), wantSHA) {
		t.Fatalf("GET sha256 download: status=%d body=%q", resp.StatusCode, string(shaBytes))
	}
	resp, _ = rt.GetRaw(t, rt.NewClient(t), "/downloads/machine/plan9/mips/acentric-machine", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unbundled platform, got %d", resp.StatusCode)
	}

	// [SRV-023] Single & bulk machine daemon upgrades over WS with SHA-256 verification.
	var m1, m2, mOff protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "old-box-1", Agents: protocol.AllAgents()}, "", &m1)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "old-box-2", Agents: protocol.AllAgents()}, "", &m2)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "offline-box", Agents: protocol.AllAgents()}, "", &mOff)

	rt.StartOutdatedLoopbackDaemon(t, m1.Machine.ID, m1.Token, "0.0.1-old")
	rt.StartOutdatedLoopbackDaemon(t, m2.Machine.ID, m2.Token, "0.0.1-old")

	// Offline machine upgrade returns 409 machine_offline.
	var errEnv protocol.ErrorEnvelope
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/offline-box/upgrade", nil, "", &errEnv)
	if resp.StatusCode != http.StatusConflict || errEnv.Error.Code != protocol.ErrMachineOffline {
		t.Fatalf("expected 409 machine_offline upgrading offline machine, got %d %+v", resp.StatusCode, errEnv)
	}

	// Verify old-box-1 starts out with current == false.
	var mView protocol.Machine
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/old-box-1", nil, "", &mView)
	if mView.Current == nil || *mView.Current {
		t.Fatalf("expected old-box-1 current:false before upgrade, got %+v", mView)
	}

	// Single upgrade old-box-1 -> status: "upgraded", current flips to true!
	var oneUpd protocol.MachineUpdate
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/old-box-1/upgrade", nil, "", &oneUpd)
	if resp.StatusCode != http.StatusOK || oneUpd.Status != "upgraded" || oneUpd.FromVersion != "0.0.1-old" || oneUpd.ToVersion != protocol.Version {
		t.Fatalf("single machine upgrade failed: %d %+v", resp.StatusCode, oneUpd)
	}
	rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/old-box-1", nil, "", &mView)
	if mView.Current == nil || !*mView.Current {
		t.Fatalf("expected old-box-1 current:true after upgrade, got %+v", mView)
	}
	// Repeat single upgrade -> status: "current".
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/old-box-1/upgrade", nil, "", &oneUpd)
	if resp.StatusCode != http.StatusOK || oneUpd.Status != "current" {
		t.Fatalf("repeat single upgrade expected current, got %d %+v", resp.StatusCode, oneUpd)
	}

	// Bulk upgrade -> upgrades ONLY remaining outdated online daemon (old-box-2)!
	var bulkUpd protocol.BulkMachineUpgradeResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/upgrade", nil, "", &bulkUpd)
	if resp.StatusCode != http.StatusOK || len(bulkUpd.Items) != 1 || bulkUpd.Items[0].Name != "old-box-2" || bulkUpd.Items[0].Status != "upgraded" {
		t.Fatalf("bulk upgrade expected 1 upgraded (old-box-2), got %d %+v", resp.StatusCode, bulkUpd)
	}

	// [SRV-024] Sandbox template rebuild -> 202 Accepted with new providerTemplateId!
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "fake-cloud", Name: "sb-rebuild-acct", APIKey: "sb-valid-key",
	}, "", nil)
	var tplBefore protocol.SandboxTemplate
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/sb-rebuild-acct/templates", protocol.CreateSandboxTemplateRequest{
		Name: "dev-img", Script: "echo setup",
	}, "", nil)
	tplBefore = rt.WaitSandboxTemplate(t, "sb-rebuild-acct", "dev-img")

	// Answered while it rebuilds, with the snapshot it had; the new one replaces it once saved.
	var tplAfter protocol.SandboxTemplate
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/sb-rebuild-acct/templates/dev-img/rebuild", nil, "", &tplAfter)
	if resp.StatusCode != http.StatusAccepted || tplAfter.Status != "building" || tplBefore.ProviderTemplateID == nil || tplAfter.ProviderTemplateID == nil || *tplAfter.ProviderTemplateID != *tplBefore.ProviderTemplateID {
		t.Fatalf("template rebuild failed: %d before=%+v after=%+v", resp.StatusCode, tplBefore, tplAfter)
	}
	tplAfter = rt.WaitSandboxTemplate(t, "sb-rebuild-acct", "dev-img")
	if tplAfter.Status != "ready" || tplAfter.ProviderTemplateID == nil || *tplAfter.ProviderTemplateID == *tplBefore.ProviderTemplateID {
		t.Fatalf("template rebuild did not replace the snapshot: before=%+v after=%+v", tplBefore, tplAfter)
	}
}

// What a call read from the provider's cache is cacheRead, as providers say it, in what usage
// answers.
func TestUsageSaysCacheRead(t *testing.T) {
	harness.Spec(t, "SRV-014")
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{Provider: "fake", Name: "fake-acc", APIKey: "valid-key"}, "", nil)
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Cached."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// cached", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{Agent: "cached", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.1.0"}, Code: "// cached"}, "", nil)
	var made protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/cached/actors", protocol.CreateActorRequest{Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow}}, "", &made)
	rt.EnqueueFakeReplyWithUsage("fake", "done", protocol.Usage{Input: 10, Output: 5, CacheRead: 7, CacheWrite: 3})
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+made.Actor.ID+"/inputs", protocol.SendInputRequest{Type: "msg", Payload: json.RawMessage(`{}`)}, "", nil)
	rt.WaitActorIdle(t, made.Actor.ID)

	_, calls := rt.GetRaw(t, rt.Client, "/v1/usage/calls", "")
	_, totals := rt.GetRaw(t, rt.Client, "/v1/usage", "")
	for name, body := range map[string][]byte{"calls": calls, "totals": totals} {
		if !strings.Contains(string(body), `"cacheRead":7`) || !strings.Contains(string(body), `"cacheWrite":3`) || strings.Contains(string(body), "cachedInput") {
			t.Fatalf("expected usage %s to say cacheRead 7 and cacheWrite 3: %s", name, body)
		}
	}
}
