package conformance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestClientSDKCoreTypedHandleSSEAndBinaries(t *testing.T) {
	harness.Spec(t, "CLI-001")
	harness.Spec(t, "CLI-002")
	harness.Spec(t, "CLI-003")

	// [CLI-002] Verify strict TypeScript type-checking of acentric.agent<typeof supportAgent>(...).
	harness.RunTypeCheck(t, "sdk/client/types_check.ts")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	var keyRes protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "sdk-key", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine},
	}, "", &keyRes)

	// Register a fake bundle for the SDK test.
	agentCode := "// client-sdk-agent-v1"
	rt.RegisterScriptedBundle(agentCode, protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "SDK agent."},
		Secrets:      []string{"SHOP_KEY"},
		Inputs:       []protocol.AgentInputDef{{Type: "ticket", Schema: map[string]any{"type": "object"}}},
	}, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "support", Code: agentCode, Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	}, "", nil)

	// Connect a loopback daemon so machines.files.write/read work end-to-end via @acentric/client.
	var mach protocol.MachineTokenResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: "sdk-box", Agents: protocol.AllAgents()}, "", &mach)
	rt.StartLoopbackDaemon(t, mach.Machine.ID, mach.Token)

	// Pre-enqueue one reply for the actor turn triggered from Node.
	rt.EnqueueFakeReply("fake", "Hello from @acentric/client SSE!")

	// Seed a blob on an actor via a second helper or create actor from JS and check blob after.
	workDir := t.TempDir()
	sdkAbs, err := filepath.Abs("../sdk/client/index.js")
	if err != nil {
		t.Fatalf("abs sdk path: %v", err)
	}

	script := fmt.Sprintf(`
import assert from 'node:assert/strict';
import { createClient, ApiError } from %q;

const client = createClient({
  baseUrl: process.env.TEST_BASE_URL,
  token: process.env.TEST_TOKEN,
});

// [CLI-001] Core namespaces + low-level call() + ApiError
const health = await client.health();
assert.equal(health.ok, true);

const me = await client.me();
assert.equal(me.kind, 'key');

const provs = await client.providers.list();
assert.ok(provs.items.length >= 2);

const acc = await client.accounts.create({ provider: 'fake', name: 'sdk-fake', apiKey: 'valid-key' });
assert.equal(acc.provider, 'fake');

const stats = await client.call('stats.get');
assert.equal(typeof stats.version, 'string');

let gotApiErr = false;
try {
  await client.actors.get('act_does_not_exist');
} catch (err) {
  assert.ok(err instanceof ApiError, 'expected ApiError instance');
  assert.equal(err.code, 'not_found');
  assert.equal(err.status, 404);
  gotApiErr = true;
}
assert.equal(gotApiErr, true);

// [CLI-002] Typed agent handle runtime behavior
const support = client.agent('support');
await support.secrets.set('SHOP_KEY', 'secret-val');
const secs = await support.secrets.list();
assert.equal(secs.items.length, 1);
assert.equal(secs.items[0].name, 'SHOP_KEY');

const { actor, created } = await support.createActor({
  externalId: 'shop:sdk',
  model: { provider: 'fake', id: 'fake-default', reasoning: 'medium' },
});
assert.equal(created, true);

// [CLI-003] SSE events stream + AbortSignal clean exit
const ac = new AbortController();
const streamPromise = (async () => {
  const seen = [];
  for await (const ev of client.actors.events(actor.id, { signal: ac.signal })) {
    seen.push(ev);
    if (ev.type === 'status' && ev.status === 'idle' && seen.some((e) => e.type === 'message')) {
      ac.abort();
      break;
    }
  }
  return seen;
})();

await support.send(actor.id, 'ticket', { subject: 'SDK test' }, { externalId: 't-1' });
const events = await streamPromise;
assert.ok(events.some((e) => e.type === 'message'), 'expected at least one SSE message event');
assert.ok(events.some((e) => e.type === 'status' && e.status === 'idle'), 'expected idle status event');

// Already-aborted AbortSignal exits cleanly without throwing
const aborted = new AbortController();
aborted.abort();
for await (const _ of client.actors.events(actor.id, { signal: aborted.signal })) {
  assert.fail('should not yield on pre-aborted signal');
}

// [CLI-003] Binary machine file write & read (Uint8Array)
const target = process.env.TEST_WORKDIR + '/sdk-bin.txt';
const wr = await client.machines.files.write('sdk-box', target, new TextEncoder().encode('binary-payload-123'));
assert.equal(wr.size, 18);
const rd = await client.machines.files.read('sdk-box', target);
assert.equal(rd.totalSize, 18);
assert.equal(new TextDecoder().decode(rd.bytes), 'binary-payload-123');

console.log(JSON.stringify({ ok: true, actorId: actor.id, events: events.length }));
`, "file://"+sdkAbs)

	stdout, stderr, code := harness.RunNodeESM(t, script, map[string]string{
		"TEST_BASE_URL": rt.BaseURL,
		"TEST_TOKEN":    keyRes.Token,
		"TEST_WORKDIR":  workDir,
	})
	if code != 0 {
		t.Fatalf("@acentric/client Node test failed (exit %d):\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, `"ok":true`) {
		t.Fatalf("unexpected Node stdout: %s", stdout)
	}
}

func TestCLIAuthProjectScaffoldingAndDeploy(t *testing.T) {
	harness.Spec(t, "CLI-004")
	harness.Spec(t, "CLI-005")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")

	var keyRes protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "cli-key", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine},
	}, "", &keyRes)

	cfgPath := filepath.Join(t.TempDir(), "creds.json")

	// [CLI-004] login stores credentials (0600) and whoami reads them.
	out, stderr, code := harness.RunCLI(t, nil, "", "login", "--url", rt.BaseURL, "--token", keyRes.Token, "--config", cfgPath, "--json")
	if code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("cli login failed (code=%d): out=%s err=%s", code, out, stderr)
	}
	fi, err := os.Stat(cfgPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 credentials file, err=%v mode=%v", err, fi.Mode().Perm())
	}

	out, stderr, code = harness.RunCLI(t, nil, "", "whoami", "--config", cfgPath, "--json")
	if code != 0 || !strings.Contains(out, `"name": "cli-key"`) {
		t.Fatalf("cli whoami failed (code=%d): out=%s err=%s", code, out, stderr)
	}

	// Bad token fails with non-zero exit code & clear error message.
	_, stderr, code = harness.RunCLI(t, nil, "", "whoami", "--server", rt.BaseURL, "--token", "ac_bogus_token")
	if code == 0 || !strings.Contains(stderr, "unauthorized") {
		t.Fatalf("expected non-zero unauthorized error, code=%d stderr=%s", code, stderr)
	}

	// [CLI-005] init + add + deploy (rejecting Node built-ins, supporting --dry-run & real upload!).
	projDir := filepath.Join(t.TempDir(), "my-agents")
	out, stderr, code = harness.RunCLI(t, nil, "", "init", projDir, "--json")
	if code != 0 || !strings.Contains(out, `"assistant"`) {
		t.Fatalf("cli init failed (code=%d): out=%s err=%s", code, out, stderr)
	}
	for _, f := range []string{"acentric.json", "package.json", "tsconfig.json", "agents/assistant.ts"} {
		if _, err := os.Stat(filepath.Join(projDir, f)); err != nil {
			t.Fatalf("expected %s created by init: %v", f, err)
		}
	}

	out, stderr, code = harness.RunCLI(t, nil, "", "add", "triage", "--dir", projDir, "--json")
	if code != 0 || !strings.Contains(out, `"triage"`) {
		t.Fatalf("cli add failed (code=%d): out=%s err=%s", code, out, stderr)
	}

	// Write a Node built-in import into agents/triage.ts and verify deploy rejects it before upload!
	if err := os.WriteFile(filepath.Join(projDir, "agents", "triage.ts"), []byte("import fs from 'node:fs';\nexport default fs;\n"), 0o644); err != nil {
		t.Fatalf("write bad agent: %v", err)
	}
	_, stderr, code = harness.RunCLI(t, nil, "", "deploy", "triage", "--dir", projDir, "--config", cfgPath)
	if code == 0 || !strings.Contains(stderr, "forbidden") {
		t.Fatalf("expected deploy to reject node:fs import, code=%d stderr=%s", code, stderr)
	}

	// Replace with clean bundle registered on the runtime and test --dry-run + real deploy!
	cleanCode := "// clean-cli-triage-v1\nexport default {};\n"
	rt.RegisterScriptedBundle(cleanCode, protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "CLI deployed triage."},
		Secrets:      []string{"TRIAGE_KEY"},
		Inputs:       []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
	}, nil, nil, nil)
	if err := os.WriteFile(filepath.Join(projDir, "agents", "triage.ts"), []byte(cleanCode), 0o644); err != nil {
		t.Fatalf("write clean agent: %v", err)
	}

	out, stderr, code = harness.RunCLI(t, nil, "", "deploy", "triage", "--dir", projDir, "--dry-run", "--json", "--config", cfgPath)
	if code != 0 || !strings.Contains(out, `"dryRun": true`) {
		t.Fatalf("cli deploy --dry-run failed (code=%d): out=%s err=%s", code, out, stderr)
	}

	out, stderr, code = harness.RunCLI(t, nil, "", "deploy", "triage", "--dir", projDir, "--config", cfgPath)
	if code != 0 || !strings.Contains(out, "deployed triage v1") || !strings.Contains(out, "TRIAGE_KEY") {
		t.Fatalf("cli deploy failed (code=%d): out=%s err=%s", code, out, stderr)
	}
}

func TestCLIFullResourceActorSSEAndOpsWorkflow(t *testing.T) {
	harness.Spec(t, "CLI-006")
	harness.Spec(t, "CLI-007")
	harness.Spec(t, "CLI-008")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")
	rt.EnableAutoSandboxDaemons(t)

	var keyRes protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "full-cli", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine},
	}, "", &keyRes)

	env := map[string]string{
		"ACENTRIC_SERVER": rt.BaseURL,
		"ACENTRIC_TOKEN":  keyRes.Token,
	}
	mustCLI := func(args ...string) string {
		t.Helper()
		out, errOut, code := harness.RunCLI(t, env, "", args...)
		if code != 0 {
			t.Fatalf("acentric %v failed (code=%d):\nstdout:\n%s\nstderr:\n%s", args, code, out, errOut)
		}
		return out
	}

	// [CLI-006] Providers, accounts, machines, sandboxes
	out := mustCLI("providers", "list", "--json")
	if !strings.Contains(out, `"fake"`) {
		t.Fatalf("expected fake provider: %s", out)
	}
	out = mustCLI("accounts", "add", "fake", "cli-fake", "--api-key", "valid-key", "--default", "--json")
	var acc protocol.Account
	_ = json.Unmarshal([]byte(out), &acc)
	if acc.ID == "" {
		t.Fatalf("expected created account: %s", out)
	}
	if !strings.Contains(mustCLI("accounts", "list"), "cli-fake") {
		t.Fatalf("accounts list missing cli-fake")
	}

	out = mustCLI("machines", "add", "cli-box", "--all-agents", "--json")
	var machTok protocol.MachineTokenResponse
	_ = json.Unmarshal([]byte(out), &machTok)
	rt.StartLoopbackDaemon(t, machTok.Machine.ID, machTok.Token)

	workDir := t.TempDir()
	out = mustCLI("machines", "exec", "cli-box", "echo hello-from-cli", "--cwd", workDir, "--json")
	if !strings.Contains(out, "hello-from-cli") {
		t.Fatalf("machines exec failed: %s", out)
	}
	targetFile := filepath.Join(workDir, "cli-file.txt")
	mustCLI("machines", "write", "cli-box", targetFile, "--content", "cli-bytes-ok")
	if got := mustCLI("machines", "read", "cli-box", targetFile); got != "cli-bytes-ok" {
		t.Fatalf("machines read expected cli-bytes-ok, got %q", got)
	}

	// Sandboxes via CLI
	if !strings.Contains(mustCLI("sandboxes", "providers"), "fake-cloud") {
		t.Fatalf("sandboxes providers missing fake-cloud")
	}
	mustCLI("sandboxes", "accounts", "add", "fake-cloud", "cli-cloud", "--api-key", "sb-valid-key")
	mustCLI("sandboxes", "templates", "create", "cli-cloud", "cli-tpl", "--script", "echo hi")
	mustCLI("sandboxes", "templates", "rebuild", "cli-cloud", "cli-tpl")
	mustCLI("sandboxes", "create", "--account", "cli-cloud", "--name", "cli-sb", "--template", "cli-tpl", "--preset", "small", "--wait", "10")
	mustCLI("sandboxes", "stop", "cli-sb")
	mustCLI("sandboxes", "start", "cli-sb")

	// [CLI-007] Agents, actors & live SSE send --follow
	agentCode := "// cli-flow-agent"
	rt.RegisterScriptedBundle(agentCode, protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "CLI agent."},
		Secrets:      []string{"CLI_SEC"},
		Inputs:       []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
	}, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "cli-agent", Code: agentCode, Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	}, "", nil)

	mustCLI("agents", "secrets", "set", "cli-agent", "CLI_SEC", "hidden")
	if !strings.Contains(mustCLI("agents", "list"), "cli-agent") {
		t.Fatalf("agents list missing cli-agent")
	}

	out = mustCLI("actors", "create", "cli-agent", "--provider", "fake", "--model", "fake-default", "--reasoning", "medium", "--json")
	var actRes protocol.CreateActorResponse
	_ = json.Unmarshal([]byte(out), &actRes)
	actorID := actRes.Actor.ID

	rt.EnqueueFakeReply("fake", "Streamed reply via CLI follow!")
	out = mustCLI("actors", "send", actorID, "--type", "message", "--payload", `{"text":"hi"}`, "--follow", "--json")
	if !strings.Contains(out, "Streamed reply via CLI follow!") || !strings.Contains(out, `"status":"idle"`) {
		t.Fatalf("actors send --follow missed streamed reply or idle status:\n%s", out)
	}
	if !strings.Contains(mustCLI("actors", "messages", actorID), "Streamed reply via CLI follow!") {
		t.Fatalf("actors messages missing assistant reply")
	}
	mustCLI("actors", "archive", actorID)
	mustCLI("actors", "unarchive", actorID)

	// [CLI-008] Usage, stats, keys, settings, backups, audit, updates
	if !strings.Contains(mustCLI("usage", "--json"), `"calls": 1`) {
		t.Fatalf("usage missing recorded call")
	}
	if !strings.Contains(mustCLI("stats", "--json"), `"actors"`) {
		t.Fatalf("stats missing actors")
	}
	out = mustCLI("keys", "create", "temp-key", "--scope", "engine", "--perm", "usage:read", "--json")
	var tmpKey protocol.CreateKeyResponse
	_ = json.Unmarshal([]byte(out), &tmpKey)
	mustCLI("keys", "revoke", tmpKey.Key.ID)

	mustCLI("settings", "search", "set", "exa", "--api-key", "exa-test-key")
	if !strings.Contains(mustCLI("settings", "search", "get"), `"exa"`) {
		t.Fatalf("settings search get missing exa")
	}
	mustCLI("settings", "search", "delete")

	bkpDir := t.TempDir()
	mustCLI("backups", "settings", "--destination", "local", "--dir", bkpDir)
	if !strings.Contains(mustCLI("backups", "create"), `"status": "ok"`) {
		t.Fatalf("backups create failed")
	}
	if !strings.Contains(mustCLI("backups", "list"), `"last"`) {
		t.Fatalf("backups list missing last")
	}

	if !strings.Contains(mustCLI("audit", "list", "--limit", "10"), `"items"`) {
		t.Fatalf("audit list missing items")
	}
	if !strings.Contains(mustCLI("updates", "status"), `"releases"`) {
		t.Fatalf("updates status missing releases")
	}
	if !strings.Contains(mustCLI("updates", "apply", "0.2.0-nightly"), `"pending"`) {
		t.Fatalf("updates apply missing pending request")
	}
	if !strings.Contains(mustCLI("updates", "cancel"), `"request": null`) {
		t.Fatalf("updates cancel did not clear request")
	}
}
