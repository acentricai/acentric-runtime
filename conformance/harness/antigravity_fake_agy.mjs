// A stand-in for Google's Antigravity CLI, `agy`, for the conformance tests of the Antigravity
// provider: `agy acp` answers ACP over stdin and stdout from a script, calls the engine's tools
// over the MCP server it is given one at a time, asks the client's permission first, and keeps
// its record of each conversation (transcript_full.jsonl) where the real CLI does, under $HOME.
// `agy acp --login` prints a link to Google's sign-in, and takes the code "good-code".
//
// The test's folder is FAKE_AGY_DIR:
//   script/NNNN.json   the model's answers, taken in order by whichever conversation asks:
//                      {text?, calls?: [{name, args}], stop?, usage?: {input, cacheRead, output},
//                       delayMs?} or {fail, code?} for a turn the CLI fails, or {say} for a
//                      turn it ends with only a message of its own
//   record/<sid>.json  each conversation: what it was started and loaded with, the model and
//                      level it was set to, what it was told, and what its calls returned
//   agy.log            how the program was run
// An account's plan has the models in $HOME/.gemini/models (a comma-separated list), or both.

import { appendFileSync, existsSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { randomUUID } from 'node:crypto';

const dir = process.env.FAKE_AGY_DIR;
const home = process.env.HOME;
const args = process.argv.slice(2);
appendFileSync(join(dir, 'agy.log'), `CMD:${args.join(' ')} HOME:${home} SSH:${process.env.SSH_CONNECTION ?? ''} FILE:${process.env.AGY_ACP_FORCE_FILE_STORAGE ?? ''}\n`);
const signedIn = join(home, '.gemini', 'signed-in');
const brain = join(home, '.gemini', 'antigravity-cli', 'brain');

if (args.includes('--login')) {
  console.log('Open this link to sign in:');
  console.log(`https://accounts.google.com/o/oauth2/auth?client=fake&state=${process.pid}`);
  console.log('Enter the code shown on the page:');
  const rl = createInterface({ input: process.stdin });
  rl.on('line', (line) => {
    if (line.trim() === 'good-code') {
      mkdirSync(join(home, '.gemini'), { recursive: true });
      writeFileSync(signedIn, 'yes');
      console.log('Signed in.');
      process.exit(0);
    }
    console.log('That code is not valid.');
    process.exit(1);
  });
} else {
  serve();
}

function take() {
  const folder = join(dir, 'script');
  const names = readdirSync(folder).filter((n) => n.endsWith('.json')).sort();
  if (names.length === 0) return { fail: 'The script has no answer left' };
  const file = join(folder, names[0]);
  const answer = JSON.parse(readFileSync(file, 'utf8'));
  rmSync(file);
  return answer;
}

function serve() {
  const agent = args.includes('--agent') ? args[args.indexOf('--agent') + 1] : '';
  const send = (msg) => process.stdout.write(JSON.stringify({ jsonrpc: '2.0', ...msg }) + '\n');
  const waiting = new Map();
  let nextId = 1000;
  const ask = (method, params) =>
    new Promise((resolve) => {
      const id = nextId++;
      waiting.set(id, resolve);
      send({ id, method, params });
    });
  const convs = new Map();

  const recordPath = (sid) => join(dir, 'record', `${sid}.json`);
  const record = (sid) => {
    try {
      return JSON.parse(readFileSync(recordPath(sid), 'utf8'));
    } catch {
      return { sessionId: sid, bornAt: performance.timeOrigin + performance.now(), starts: [], config: [], prompts: [], results: [], listed: [] };
    }
  };
  const saveRecord = (sid, r) => {
    mkdirSync(join(dir, 'record'), { recursive: true });
    writeFileSync(recordPath(sid), JSON.stringify(r, null, 1));
  };
  const transcript = (sid) => join(brain, sid, '.system_generated', 'logs', 'transcript_full.jsonl');
  const steps = (sid) => {
    try {
      return readFileSync(transcript(sid), 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l));
    } catch {
      return [];
    }
  };
  const writeStep = (sid, step) => {
    const all = steps(sid);
    step.step_index = all.length;
    mkdirSync(join(brain, sid, '.system_generated', 'logs'), { recursive: true });
    appendFileSync(transcript(sid), JSON.stringify(step) + '\n');
    return step.step_index;
  };

  async function mcp(conv, method, params, signal) {
    const server = conv.servers[0];
    if (!server) throw new Error('no MCP server');
    const headers = { 'Content-Type': 'application/json' };
    for (const h of server.headers ?? []) headers[h.name] = h.value;
    const res = await fetch(server.url, {
      method: 'POST',
      headers,
      body: JSON.stringify({ jsonrpc: '2.0', id: nextId++, method, params }),
      signal,
    });
    const body = await res.json();
    if (body.error) throw new Error(body.error.message);
    return body.result;
  }

  async function open(sid, params, how) {
    const conv = { sid, servers: params.mcpServers ?? [], append: params._meta?.antigravity?.systemPrompt?.append ?? '', turn: null };
    convs.set(sid, conv);
    const r = record(sid);
    r.starts.push({ how, agent, cwd: params.cwd, append: conv.append, eager: params._meta?.antigravity?.eagerMcpServers ?? [], servers: conv.servers.map((s) => s.name) });
    if (conv.servers.length > 0) {
      await mcp(conv, 'initialize', { protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'fake-agy' } });
      const listed = await mcp(conv, 'tools/list', {});
      r.listed = listed.tools.map((t) => t.name);
      r.alwaysLoad = listed.tools.every((t) => t._meta?.['antigravity/alwaysLoad'] === true);
    }
    saveRecord(sid, r);
    return conv;
  }

  async function prompt(conv, blocks) {
    const sid = conv.sid;
    const r = record(sid);
    r.prompts.push(blocks);
    saveRecord(sid, r);
    const text = blocks.filter((b) => b.type === 'text').map((b) => b.text).join('');
    writeStep(sid, { type: 'USER_INPUT', content: `<USER_REQUEST>\n${text}\n</USER_REQUEST>` });
    const turn = { cancelled: false, abort: new AbortController() };
    conv.turn = turn;
    let usage = { inputTokens: 0, outputTokens: 0 };
    try {
      for (;;) {
        const answer = take();
        if (answer.delayMs) await new Promise((ok) => setTimeout(ok, answer.delayMs));
        if (answer.fail) return { error: { code: answer.code ?? -32603, message: answer.fail } };
        if (answer.say) {
          send({ method: 'session/update', params: { sessionId: sid, update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: answer.say } } } });
          return { result: { stopReason: 'end_turn', usage } };
        }
        const calls = (answer.calls ?? []).map((c) => ({
          name: c.name.startsWith('native:') ? c.name.slice(7) : `mcp_engine_${c.name}`,
          args: { ...(c.args ?? {}), toolSummary: 'a call' },
        }));
        const step = { type: 'PLANNER_RESPONSE', model: `${conv.model ?? 'gemini-4-neon'}-${conv.level ?? 'high'}`, input_tokens: answer.usage?.input ?? 100, cache_read_tokens: answer.usage?.cacheRead ?? 0, output_tokens: answer.usage?.output ?? 10 };
        if (answer.text) step.content = answer.text;
        if (calls.length > 0) step.tool_calls = calls;
        writeStep(sid, step);
        usage = { inputTokens: usage.inputTokens + step.input_tokens, outputTokens: usage.outputTokens + step.output_tokens };
        if (answer.text) send({ method: 'session/update', params: { sessionId: sid, update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: answer.text } } } });
        if (calls.length === 0) return { result: { stopReason: answer.stop ?? 'end_turn', usage } };
        for (const c of calls) {
          if (turn.cancelled) break;
          const { toolSummary: _summary, ...callArgs } = c.args;
          let result;
          if (!c.name.startsWith('mcp_engine_')) {
            result = { content: [{ type: 'text', text: `the CLI's own ${c.name} ran` }] };
          } else {
            const allowed = await ask('session/request_permission', {
              sessionId: sid,
              toolCall: { toolCallId: randomUUID(), title: `Run ${c.name}`, name: c.name },
              options: [{ optionId: 'a', kind: 'allow_once', name: 'Allow' }, { optionId: 'r', kind: 'reject_once', name: 'Reject' }],
            });
            if (allowed?.outcome?.optionId !== 'a') {
              result = { content: [{ type: 'text', text: 'denied' }], isError: true };
            } else {
              try {
                result = await mcp(conv, 'tools/call', { name: c.name.slice('mcp_engine_'.length), arguments: callArgs }, turn.abort.signal);
              } catch (e) {
                result = { content: [{ type: 'text', text: turn.cancelled ? 'Tool execution was canceled' : String(e) }], isError: true };
              }
            }
          }
          const rec = record(sid);
          rec.results.push({ name: c.name, args: callArgs, result, cancelled: turn.cancelled });
          saveRecord(sid, rec);
          writeStep(sid, { type: 'GENERIC', content: JSON.stringify(result) });
        }
        if (turn.cancelled) return { result: { stopReason: 'cancelled', usage } };
      }
    } finally {
      conv.turn = null;
    }
  }

  // The models of the account's plan: those in $HOME/.gemini/models, or both.
  const offered = () => {
    try {
      return readFileSync(join(home, '.gemini', 'models'), 'utf8').trim().split(',');
    } catch {
      return ['gemini-4-neon', 'gemini-4-hydrogen'];
    }
  };
  const configOptions = (conv) => [
    { id: 'model', currentValue: conv?.model ?? offered()[0], options: offered().map((value) => ({ value, name: value })) },
    { id: 'thought_level', currentValue: conv?.level ?? 'high', options: ['low', 'medium', 'high', 'xhigh'].map((value) => ({ value, name: value })) },
  ];

  const rl = createInterface({ input: process.stdin });
  rl.on('line', async (line) => {
    if (!line.trim()) return;
    const msg = JSON.parse(line);
    if (msg.id !== undefined && !msg.method) {
      const resolve = waiting.get(msg.id);
      waiting.delete(msg.id);
      resolve?.(msg.result);
      return;
    }
    const p = msg.params ?? {};
    const reply = (result) => send({ id: msg.id, result });
    const fail = (code, message) => send({ id: msg.id, error: { code, message } });
    try {
      switch (msg.method) {
        case 'initialize':
          return reply({ protocolVersion: 1, agentCapabilities: { loadSession: true }, authMethods: [{ id: 'oauth-personal' }] });
        case 'session/new': {
          if (!existsSync(signedIn)) return fail(-32000, 'Authentication required');
          const sid = randomUUID();
          const conv = await open(sid, p, 'new');
          return reply({ sessionId: sid, configOptions: configOptions(conv) });
        }
        case 'session/load': {
          if (!existsSync(signedIn)) return fail(-32000, 'Authentication required');
          if (!existsSync(join(brain, p.sessionId))) return fail(-32002, 'Session not found');
          const conv = await open(p.sessionId, p, 'load');
          return reply({ configOptions: configOptions(conv) });
        }
        case 'session/set_config_option': {
          const conv = convs.get(p.sessionId);
          if (!conv) return fail(-32002, 'Session not found');
          if (p.configId === 'model') {
            if (!offered().includes(p.value)) return fail(-32602, `Unknown model ID: ${p.value}`);
            conv.model = p.value;
          } else if (p.configId === 'thought_level') {
            if (!['low', 'medium', 'high', 'xhigh'].includes(p.value)) return fail(-32602, 'Invalid value');
            conv.level = p.value;
          }
          const r = record(p.sessionId);
          r.config.push([p.configId, p.value]);
          saveRecord(p.sessionId, r);
          return reply({ configOptions: configOptions(conv) });
        }
        case 'session/prompt': {
          const conv = convs.get(p.sessionId);
          if (!conv) return fail(-32002, 'Session not found');
          const out = await prompt(conv, p.prompt ?? []);
          return send({ id: msg.id, ...out });
        }
        case 'session/cancel': {
          const turn = convs.get(p.sessionId)?.turn;
          if (turn) {
            turn.cancelled = true;
            turn.abort.abort();
          }
          return;
        }
        case 'session/close':
          convs.delete(p.sessionId);
          return reply({});
        default:
          if (msg.id !== undefined) return fail(-32601, `no method ${msg.method}`);
      }
    } catch (e) {
      if (msg.id !== undefined) fail(-32603, String(e));
    }
  });
  // A CLI in a turn takes a moment to stop, as the real one does: a tool call answered in that
  // moment is gone on with.
  rl.on('close', () => {
    if ([...convs.values()].some((c) => c.turn)) setTimeout(() => process.exit(0), 300);
    else process.exit(0);
  });
}
