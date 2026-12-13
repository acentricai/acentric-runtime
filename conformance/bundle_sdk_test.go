package conformance_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestAgentSDKValidationOperationsAndTypes(t *testing.T) {
	harness.Spec(t, "SDK-001")
	harness.Spec(t, "SDK-002")
	harness.Spec(t, "SDK-003")
	harness.Spec(t, "SDK-004")
	harness.Spec(t, "SDK-005")
	harness.Spec(t, "SDK-006")

	root := harness.RepoRoot(t)
	sdkPath := filepath.Join(root, "sdk", "agent", "index.js")
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available to run @acentric/agent SDK conformance")
	}

	// Run real ES module verification of @acentric/agent (zero deps) inside Node.
	script := `
import assert from 'node:assert/strict';
import { Agent, tool, InvalidAgent, SecretNotSet, BUNDLE_ENTRY, BUNDLE_PROTOCOL } from ` + mustJSON(sdkPath) + `;

const ENTRY = Symbol.for(BUNDLE_ENTRY);

function objSchema(fields, jsonProps) {
  return {
    '~standard': {
      version: 1,
      vendor: 'test',
      validate(value) {
        if (!value || typeof value !== 'object' || Array.isArray(value)) {
          return { issues: [{ message: 'expected object' }] };
        }
        const out = {};
        for (const [k, rule] of Object.entries(fields)) {
          const v = value[k];
          if (v === undefined && rule.default !== undefined) { out[k] = rule.default; continue; }
          if (typeof v !== rule.type) return { issues: [{ message: 'invalid ' + k, path: [k] }] };
          out[k] = rule.transform ? rule.transform(v) : v;
        }
        return { value: out };
      },
      jsonSchema: { input: () => ({ type: 'object', properties: jsonProps }) },
    },
  };
}

// [SDK-001] Structural validation violations throw InvalidAgent
const badCases = [
  () => new Agent({ providers: [], instructions: 'hi' })[ENTRY].describe(),
  () => new Agent({ providers: [{ id: 'anthropic' }, { id: 'anthropic' }], instructions: 'hi' })[ENTRY].describe(),
  () => new Agent({ providers: [{ id: 'anthropic' }], instructions: 'hi', secrets: ['123BAD'] })[ENTRY].describe(),
  () => new Agent({ providers: [{ id: 'anthropic' }], instructions: 'hi', tools: { bash: { description: 'collide', schema: objSchema({}, {}), execute: () => 'x' } } })[ENTRY].describe(),
  () => new Agent({ providers: [{ id: 'anthropic' }], instructions: 'hi', inputs: { notice: { schema: objSchema({}, {}), handler: () => 'x' } } })[ENTRY].describe(),
  () => new Agent({ providers: [{ id: 'anthropic' }], instructions: 'hi', subagents: { helper: { description: 'Helps' } } })[ENTRY].describe(),
];
for (const fn of badCases) {
  assert.throws(fn, InvalidAgent);
}

// [SDK-002] Valid agent description
const lookup = tool({
  description: 'Look up order',
  schema: objSchema({ id: { type: 'string' } }, { id: { type: 'string' } }),
  retrySafe: true,
  execute: async ({ id }, ctx) => {
    const key = await ctx.secrets.get('SHOP_KEY');
    return 'order:' + id + ':' + key;
  },
});

const agent = new Agent({
  providers: [{ id: 'anthropic', compaction: { 'claude-sonnet-4-6': { thresholdTokens: 150000 } } }, { id: 'openai' }],
  machine: true,
  webSearch: true,
  mcp: true,
  secrets: ['SHOP_KEY', 'UNSET_KEY'],
  configuration: objSchema({ shop: { type: 'string', default: 'Acme' } }, { shop: { type: 'string' } }),
  instructions: ({ configuration, machine }) => 'Shop=' + configuration.shop + ' cwd=' + machine.cwd,
  tools: { lookup_order: lookup },
  inputs: {
    ticket: {
      schema: objSchema({ from: { type: 'string' } }, { from: { type: 'string' } }),
      handler: ({ from }) => 'Ticket from ' + from,
    },
  },
  subagents: {
    researcher: {
      description: 'Researches docs',
      schema: objSchema({ topic: { type: 'string' } }, { topic: { type: 'string' } }),
      create: async ({ topic }) => ({ model: { provider: 'anthropic', id: 'claude-sonnet-5-5' }, configuration: { topic } }),
    },
    inherit_model: {
      description: 'Reuse the actor model',
      create: (_, context) => ({ model: context.model }),
    },
    bare: {
      description: 'Given no model',
      create: () => ({ configuration: {} }),
    },
  },
});

const entry = agent[ENTRY];
assert.equal(entry.protocol, BUNDLE_PROTOCOL);
const def = entry.describe();
assert.equal(def.machine, true);
assert.equal(def.webSearch, true);
assert.equal(def.mcp, true);
assert.equal(def.instructions.kind, 'dynamic');
assert.equal(def.subagents[0].agent, 'researcher');

const ctx = {
  agent: { id: 'agt_1', name: 'support' },
  actor: { id: 'act_1', name: null, externalId: null },
  model: { provider: 'anthropic', id: 'claude-sonnet-4-6', reasoning: 'medium' },
  configuration: { shop: 'Acme' },
  machine: { id: 'mch_1', cwd: '/workspace' },
};
const host = {
  secret: async (n) => (n === 'SHOP_KEY' ? 's3cr3t' : undefined),
  file: async () => undefined,
};

// [SDK-003] configuration.validate defaults + non-JSON rejection
const cfgDefault = await entry.call({ op: 'configuration.validate', value: null }, ctx, host, new AbortController().signal);
assert.deepEqual(cfgDefault, { ok: true, value: { shop: 'Acme' } });

const badJsonAgent = new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'hi',
  configuration: objSchema({ at: { type: 'string', transform: (s) => new Date(s) } }, { at: { type: 'string' } }),
});
const badCfg = await badJsonAgent[ENTRY].call({ op: 'configuration.validate', value: { at: '2026-01-01' } }, ctx, host, new AbortController().signal);
assert.equal(badCfg.ok, false);
assert.equal(badCfg.kind, 'invalid');

// [SDK-004] instructions.make sync + async rejection
const ins = await entry.call({ op: 'instructions.make' }, ctx, host, new AbortController().signal);
assert.deepEqual(ins, { ok: true, value: 'Shop=Acme cwd=/workspace' });

const asyncInstrAgent = new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: async () => 'nope',
});
const badIns = await asyncInstrAgent[ENTRY].call({ op: 'instructions.make' }, ctx, host, new AbortController().signal);
assert.equal(badIns.ok, false);
assert.equal(badIns.kind, 'error');

// [SDK-005] tool.execute, input.handle, subagent.create, SecretNotSet, undeclared secret rejection
const toolRes = await entry.call({ op: 'tool.execute', name: 'lookup_order', args: { id: '42' } }, ctx, host, new AbortController().signal);
assert.deepEqual(toolRes, { ok: true, value: 'order:42:s3cr3t' });

const inputRes = await entry.call({ op: 'input.handle', type: 'ticket', payload: { from: 'sam@example.com' } }, ctx, host, new AbortController().signal);
assert.deepEqual(inputRes, { ok: true, value: 'Ticket from sam@example.com' });

const subRes = await entry.call({ op: 'subagent.create', alias: 'researcher', params: { topic: 'billing' } }, ctx, host, new AbortController().signal);
assert.deepEqual(subRes, { ok: true, value: { model: { provider: 'anthropic', id: 'claude-sonnet-5-5' }, configuration: { topic: 'billing' } } });
const persistent = { provider: 'openai', id: 'gpt-6.3-astra', reasoningMode: 'persistent' };
const inheritModel = (model) => entry.call({ op: 'subagent.create', alias: 'inherit_model', params: {} }, { ...ctx, model }, host, new AbortController().signal);
assert.deepEqual(await inheritModel(persistent), { ok: true, value: { model: persistent } });
assert.equal((await inheritModel({ ...persistent, reasoning: 'max' })).ok, false);
assert.equal((await inheritModel({ ...persistent, reasoningMode: 'unknown' })).ok, false);
const bareRes = await entry.call({ op: 'subagent.create', alias: 'bare', params: {} }, ctx, host, new AbortController().signal);
assert.equal(bareRes.ok, false);
assert.match(bareRes.error.message, /must return a model with provider and id/);

// The same audio sources work in handlers and tool results.
let source;
let mediaKind = 'audio';
const clip = () => [{ type: mediaKind, source }];
const audioAgent = new Agent({
  providers: [{ id: 'openai' }], instructions: 'Listen',
  inputs: { clip: { schema: objSchema({}, {}), handler: clip } },
  tools: { listen: { description: 'Listen', schema: objSchema({}, {}), execute: clip } },
})[ENTRY];
for (const op of [{op:'input.handle', type:'clip', payload:{}}, {op:'tool.execute', name:'listen', args:{}}]) {
  for (source of [
    { type:'base64', mediaType:'audio/pcm', sampleRate:16000, data:'AAA=' },
    { type:'blob', mediaType:'audio/mpeg', digest:'a'.repeat(64), size:2 },
  ]) {
    const result = await audioAgent.call(op, ctx, host, new AbortController().signal);
    assert.deepEqual(result.value, clip());
  }
  for (source of [
    { type:'url', url:'https://example.org/a.mp3' },
    { type:'file_id', id:'hidden' },
    { type:'base64', mediaType:'audio/pcm', data:'AAA=' },
    { type:'base64', mediaType:'audio/pcm', sampleRate:48001, data:'AAA=' },
    { type:'base64', mediaType:'audio/flac', data:'AAA=' },
    { type:'base64', mediaType:'audio/mpeg', sampleRate:16000, data:'AAA=' },
  ]) {
    const result = await audioAgent.call(op, ctx, host, new AbortController().signal);
    assert.equal(result.ok, false);
  }
}

mediaKind = 'video';
for (const op of [{op:'input.handle',type:'clip',payload:{}}, {op:'tool.execute',name:'listen',args:{}}]) {
  for (const [s, ok] of [
    [{type:'base64',mediaType:'video/mp4',data:'AQID'}, true],
    [{type:'blob',mediaType:'video/webm',digest:'b'.repeat(64),size:3}, true],
    [{type:'url',url:'file:///etc/passwd'}, false],
    [{type:'file_id',id:'file-x'}, false],
    [{type:'base64',mediaType:'video/mp4',sampleRate:1,data:'AQID'}, false],
    [{type:'base64',mediaType:'image/png',data:'AQID'}, false],
  ]) {
    source = s;
    const result = await audioAgent.call(op, ctx, host, new AbortController().signal);
    assert.equal(result.ok, ok);
  }
}

// SecretNotSet when declared secret is unset
const unsetAgent = new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'hi',
  secrets: ['UNSET_KEY'],
  tools: {
    t: {
      description: 'reads unset',
      schema: objSchema({}, {}),
      execute: async (_, c) => { await c.secrets.get('UNSET_KEY'); return 'ok'; },
    },
  },
});
const unsetRes = await unsetAgent[ENTRY].call({ op: 'tool.execute', name: 't', args: {} }, ctx, host, new AbortController().signal);
assert.equal(unsetRes.ok, false);
assert.equal(unsetRes.error.name, 'SecretNotSet');

// Undeclared secret rejected by SDK
const undeclaredAgent = new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'hi',
  secrets: ['SHOP_KEY'],
  tools: {
    t: {
      description: 'reads undeclared',
      schema: objSchema({}, {}),
      execute: async (_, c) => { await c.secrets.get('OTHER'); return 'ok'; },
    },
  },
});
const undRes = await undeclaredAgent[ENTRY].call({ op: 'tool.execute', name: 't', args: {} }, ctx, host, new AbortController().signal);
assert.equal(undRes.ok, false);
assert.match(undRes.error.message, /not declared/);

// Ensure SecretNotSet class is constructible
assert.equal(new SecretNotSet('X').name, 'SecretNotSet');
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("SDK conformance script failed: %v\n%s", err, string(out))
	}

	// Verify types_check.ts exists and references @acentric/agent exports cleanly ([SDK-006])
	typesPath := filepath.Join(root, "sdk", "agent", "types_check.ts")
	rawTypes, err := os.ReadFile(typesPath)
	if err != nil || !strings.Contains(string(rawTypes), "CreateActorOf") || !strings.Contains(string(rawTypes), "ConfigurationOf") {
		t.Fatalf("expected sdk/agent/types_check.ts with type extractors: %v", err)
	}
}

func TestBundleProtocolAndGuardedHostDefenseInDepth(t *testing.T) {
	harness.Spec(t, "BUND-001")
	harness.Spec(t, "BUND-002")

	// Verify BundleProtocol constant & fake executor round-trip
	if protocol.BundleProtocolVersion != 1 || protocol.BundleEntrySymbol != "acentric.bundle" {
		t.Fatalf("unexpected bundle protocol constants")
	}
	def := harness.FakeExecutorInspect(t, "dep_1", protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "anthropic"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "hello"},
		Secrets:      []string{"ALLOWED_KEY"},
	})
	if len(def.Providers) != 1 || def.Secrets[0] != "ALLOWED_KEY" {
		t.Fatalf("unexpected fake inspect definition: %+v", def)
	}

	// Defense-in-depth GuardedHost allows declared secrets and blocks undeclared secrets
	val, ok, err := harness.GuardedSecretCheck([]string{"ALLOWED_KEY"}, map[string]string{
		"ALLOWED_KEY": "good",
		"OTHER_KEY":   "leaked",
	}, "ALLOWED_KEY")
	if err != nil || !ok || val != "good" {
		t.Fatalf("expected declared secret allowed, got val=%q ok=%v err=%v", val, ok, err)
	}

	if _, _, err := harness.GuardedSecretCheck([]string{"ALLOWED_KEY"}, map[string]string{
		"OTHER_KEY": "leaked",
	}, "OTHER_KEY"); err == nil {
		t.Fatalf("expected GuardedHost to reject undeclared secret OTHER_KEY")
	}

	// GuardedHost refuses file I/O when actor has no machine
	if err := harness.GuardedFileCheck(false, protocol.MachineFileRequest{Op: "read", Path: "a.txt"}); err == nil {
		t.Fatalf("expected GuardedHost to reject file access when hasMachine=false")
	}
	if err := harness.GuardedFileCheck(true, protocol.MachineFileRequest{Op: "read", Path: "a.txt"}); err != nil {
		t.Fatalf("expected GuardedHost to allow file access when hasMachine=true, got %v", err)
	}
}

func TestWorkerdIsolateExecutionCancellationFilesAndRecovery(t *testing.T) {
	harness.Spec(t, "BUND-003")
	harness.Spec(t, "BUND-004")
	harness.Spec(t, "BUND-005")
	harness.Spec(t, "BUND-006")

	w := harness.StartWorkerd(t)
	if w == nil {
		t.Skip("workerd binary not installed in this environment (install workerd or set ACENTRIC_WORKERD_BIN to run live isolate tests)")
	}

	root := harness.RepoRoot(t)
	sdkSource, err := os.ReadFile(filepath.Join(root, "sdk", "agent", "index.js"))
	if err != nil {
		t.Fatalf("read sdk/agent/index.js: %v", err)
	}

	// Loopback server to test real mid-fetch AbortSignal cancellation across workerd boundary
	var serverSawAbort atomic.Bool
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			serverSawAbort.Store(true)
		case <-time.After(10 * time.Second):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("too-late"))
		}
	}))
	defer slowServer.Close()

	// Build a single ES module combining @acentric/agent + a real test agent!
	bundleCode := strings.ReplaceAll(string(sdkSource), "export ", "") + `
function anyObjSchema() {
  return {
    '~standard': {
      version: 1,
      vendor: 'test',
      validate: (v) => ({ value: v ?? {} }),
      jsonSchema: { input: () => ({ type: 'object', properties: {} }) },
    },
  };
}

export default new Agent({
  providers: [{ id: 'anthropic' }],
  machine: true,
  secrets: ['API_KEY'],
  instructions: ({ machine }) => 'Hello from workerd at ' + machine.cwd,
  tools: {
    read_secret: {
      description: 'Reads secret and writes/reads a file on machine',
      schema: anyObjSchema(),
      execute: async (_args, ctx) => {
        const key = await ctx.secrets.get('API_KEY');
        await ctx.machine.write('/workspace/out.txt', 'secret-ok:' + key);
        const content = await ctx.machine.readText('/workspace/out.txt');
        return content;
      },
    },
    slow_fetch: {
      description: 'Performs a slow fetch honoring ctx.signal',
      schema: anyObjSchema(),
      execute: async ({ url }, ctx) => {
        const res = await fetch(url, { signal: ctx.signal });
        return await res.text();
      },
    },
  },
});
`

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// [BUND-003] Inspect real @acentric/agent bundle inside workerd
	def, err := w.Inspect(ctx, "dep_test_v1", bundleCode)
	if err != nil {
		t.Fatalf("workerd Inspect failed: %v", err)
	}
	if !def.Machine || def.Instructions.Kind != "dynamic" || len(def.Tools) != 2 {
		t.Fatalf("unexpected workerd AgentDefinition: %+v", def)
	}

	bctx := protocol.BundleContext{
		Agent:   protocol.BundleAgentRef{ID: "agt_1", Name: "tester"},
		Actor:   protocol.BundleActorRef{ID: "act_1"},
		Model:   protocol.BundleModelRef{Provider: "anthropic", ID: "claude-sonnet-4-6", Reasoning: protocol.ReasoningMedium},
		Machine: &protocol.BundleMachineRef{ID: "mch_1", Cwd: "/workspace"},
	}
	host := &harness.BundleHostFuncs{
		Secrets: map[string]string{"API_KEY": "workerd-secret-99"},
		Files:   map[string][]byte{},
	}

	// [BUND-005] Call with empty code string (proving code cache hit) + secret + chunked file write/read!
	outcome, err := w.Call(ctx, "dep_test_v1", "", def.Secrets, protocol.BundleOp{
		Op:   protocol.BundleOpToolExecute,
		Name: "read_secret",
		Args: json.RawMessage(`{}`),
	}, bctx, host)
	if err != nil || !outcome.OK {
		t.Fatalf("workerd tool.execute failed: err=%v outcome=%+v", err, outcome)
	}
	var gotStr string
	_ = json.Unmarshal(outcome.Value, &gotStr)
	if gotStr != "secret-ok:workerd-secret-99" {
		t.Fatalf("expected 'secret-ok:workerd-secret-99', got %q", gotStr)
	}
	if string(host.Files["/workspace/out.txt"]) != "secret-ok:workerd-secret-99" {
		t.Fatalf("expected file written via host.file RPC, got %q", string(host.Files["/workspace/out.txt"]))
	}

	// [BUND-004] Real AbortSignal cancellation mid-fetch!
	cancelCtx, cancelCall := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancelCall()
	start := time.Now()
	_, callErr := w.Call(cancelCtx, "dep_test_v1", bundleCode, def.Secrets, protocol.BundleOp{
		Op:   protocol.BundleOpToolExecute,
		Name: "slow_fetch",
		Args: json.RawMessage(`{"url":` + mustJSON(slowServer.URL) + `}`),
	}, bctx, host)
	if callErr == nil {
		t.Fatalf("expected slow_fetch to fail with context cancellation")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancellation took too long (%s); expected prompt abort", elapsed)
	}
	// Give the loopback server handler a brief moment to observe request cancellation.
	deadline := time.Now().Add(2 * time.Second)
	for !serverSawAbort.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !serverSawAbort.Load() {
		t.Fatalf("expected workerd ctx.signal abort to cancel outbound HTTP fetch on server")
	}

	// [BUND-006] Ping telemetry + transparent crash recovery after SIGKILL!
	loaded, _, _, err := w.Ping(ctx)
	if err != nil || loaded < 1 {
		t.Fatalf("Ping failed: loaded=%d err=%v", loaded, err)
	}
	if err := w.KillProcess(); err != nil {
		t.Fatalf("KillProcess: %v", err)
	}
	// Next call automatically restarts workerd and reloads bundle seamlessly!
	recovered, err := w.Call(ctx, "dep_test_v1", bundleCode, def.Secrets, protocol.BundleOp{
		Op: protocol.BundleOpInstructionsMake,
	}, bctx, host)
	if err != nil || !recovered.OK {
		t.Fatalf("workerd did not recover after SIGKILL: err=%v outcome=%+v", err, recovered)
	}
	var recoveredInstr string
	_ = json.Unmarshal(recovered.Value, &recoveredInstr)
	if recoveredInstr != "Hello from workerd at /workspace" {
		t.Fatalf("unexpected recovered instruction: %q", recoveredInstr)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
