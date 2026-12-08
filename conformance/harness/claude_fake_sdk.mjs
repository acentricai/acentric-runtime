// A stand-in for the Claude Agent SDK and its Claude Code, for the conformance tests of the
// Claude provider: a session that answers from a script, calls the tools of the server it is
// given over MCP as Claude Code does, and keeps its transcript in the session store it is given.
//
// It is run by the provider's own host, as the SDK is. The test's folder is FAKE_CLAUDE_DIR:
//   script/NNNN.json   the model's answers, taken in order by whichever session asks
//                      ({content, stop?, usage?}, or {fail, limited?, error?, terminal?, limitType?,
//                      errorCode?} for a call the SDK gives up on)
//   record/NNNN.json   each session: what it was started with, heard, resumed with, and got

import { mkdirSync, readFileSync, readdirSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

const dir = process.env.FAKE_CLAUDE_DIR;
const tag = Math.random().toString(36).slice(2, 8);
let made = 0;

function take() {
  const folder = join(dir, 'script');
  const names = readdirSync(folder).filter((name) => name.endsWith('.json')).sort();
  if (names.length === 0) throw new Error('The script has no answer left');
  const file = join(folder, names[0]);
  const answer = JSON.parse(readFileSync(file, 'utf8'));
  rmSync(file);
  return answer;
}

function recordFile() {
  const folder = join(dir, 'record');
  mkdirSync(folder, { recursive: true });
  const counter = join(folder, 'next');
  let next = 1;
  try {
    next = Number(readFileSync(counter, 'utf8')) || 1;
  } catch {}
  writeFileSync(counter, String(next + 1));
  return join(folder, `${String(next).padStart(4, '0')}.json`);
}

export function query(params) {
  const { options } = params;
  const store = options.sessionStore;
  const resume = options.resume;
  const sessionId = resume ?? options.sessionId;
  const key = { projectKey: 'project', sessionId };
  const abort = options.abortController.signal;
  const file = recordFile();
  const {
    sessionStore: _store,
    abortController: _abort,
    mcpServers: _servers,
    stderr: _stderr,
    ...plain
  } = options;
  const started = {
    options: plain,
    mcpServers: Object.keys(options.mcpServers ?? {}),
    listed: null,
    heard: [],
    resumedWith: null,
    results: [],
    stopped: false,
  };
  const save = () => {
    writeFileSync(`${file}.tmp`, JSON.stringify(started));
    renameSync(`${file}.tmp`, file);
  };
  save();
  const server = options.mcpServers?.engine;
  let next = 0;
  const waiting = new Map();
  let onmessage;
  const transport = {
    set onmessage(handler) {
      onmessage = handler;
    },
    get onmessage() {
      return onmessage;
    },
    async start() {},
    async send(message) {
      waiting.get(message.id)?.(message);
      waiting.delete(message.id);
    },
    async close() {},
  };
  const ask = (method, rpcParams) =>
    new Promise((resolve) => {
      next += 1;
      waiting.set(next, resolve);
      onmessage?.({ jsonrpc: '2.0', id: next, method, params: rpcParams });
    });
  let last = null;
  let lastFailed = false;
  const write = async (entry) => {
    await store.append(key, [entry]);
    last = String(entry.uuid);
  };
  const aborted = () =>
    new Promise((resolve) => abort.addEventListener('abort', () => resolve(undefined), { once: true }));

  async function* events() {
    await server?.instance.connect(transport);
    await ask('initialize', { protocolVersion: '2025-06-18' });
    started.listed = (await ask('tools/list', {})).result ?? null;
    if (resume !== undefined) {
      started.resumedWith = await store.load(key);
      const end = started.resumedWith?.at(-1);
      last = end === undefined ? null : String(end.uuid);
    }
    save();
    const input = params.prompt[Symbol.asyncIterator]();
    for (;;) {
      if (abort.aborted) return;
      const told = await Promise.race([input.next(), aborted().then(() => ({ done: true }))]);
      if (told.done === true) return;
      started.heard.push(told.value);
      save();
      made += 1;
      await write({ type: 'user', uuid: `${tag}-u${made}`, parentUuid: last, message: told.value.message });
      // The model answers until it stops calling tools.
      for (;;) {
        const answer = take();
        if (answer.hang === true) {
          // A call the model never answers: it waits until the session is stopped.
          await aborted();
          return;
        }
        if ('fail' in answer) {
          if (answer.limited === true) {
            yield {
              type: 'rate_limit_event',
              rate_limit_info: {
                status: 'rejected',
                resetsAt: Date.now() / 1000 + (answer.resetsIn ?? 3600),
                ...(answer.limitType ? { rateLimitType: answer.limitType } : {}),
                ...(answer.errorCode ? { errorCode: answer.errorCode } : {}),
              },
            };
          }
          yield {
            type: 'assistant',
            parent_tool_use_id: null,
            uuid: 'x',
            message: { content: [{ type: 'text', text: answer.fail }] },
            ...(answer.error ? { error: answer.error } : {}),
          };
          yield { type: 'result', subtype: 'success', terminal_reason: answer.terminal ?? 'api_error', result: answer.fail };
          lastFailed = true;
          break;
        }
        made += 1;
        const id = `msg_${tag}_${made}`;
        yield {
          type: 'stream_event',
          parent_tool_use_id: null,
          event: {
            type: 'message_start',
            message: {
              id,
              model: options.model,
              usage: answer.usage ?? {
                input_tokens: 10,
                cache_read_input_tokens: 90,
                cache_creation_input_tokens: 5,
                cache_creation: { ephemeral_5m_input_tokens: 5, ephemeral_1h_input_tokens: 0 },
              },
            },
          },
        };
        for (const [index, block] of answer.content.entries()) {
          const uuid = `${tag}-a${made}-${index}`;
          await write({ type: 'assistant', uuid, parentUuid: last, message: { id, content: [block] } });
          yield { type: 'assistant', parent_tool_use_id: null, uuid, message: { id, content: [block] } };
        }
        yield {
          type: 'stream_event',
          parent_tool_use_id: null,
          event: {
            type: 'message_delta',
            delta: { stop_reason: answer.stop ?? 'end_turn' },
            usage: { output_tokens: 7 },
          },
        };
        yield { type: 'stream_event', parent_tool_use_id: null, event: { type: 'message_stop' } };
        const calls = answer.content.filter(
          (block) => block.type === 'tool_use' && block.name !== 'WebSearch',
        );
        const searched = answer.content.some((block) => block.name === 'WebSearch');
        if (calls.length === 0 && !searched) break;
        const results = [];
        for (const call of calls) {
          const reply = await Promise.race([
            ask('tools/call', {
              name: String(call.name),
              arguments: call.input ?? {},
              _meta: { 'claudecode/toolUseId': String(call.id) },
            }),
            aborted(),
          ]);
          if (reply === undefined) return;
          started.results.push({ id: String(call.id), result: reply.result ?? {} });
          save();
          results.push({ type: 'tool_result', tool_use_id: call.id ?? '', ...reply.result });
        }
        made += 1;
        await write({
          type: 'user',
          uuid: `${tag}-r${made}`,
          parentUuid: last,
          message: { role: 'user', content: results },
        });
      }
      if (!lastFailed) {
        yield { type: 'result', subtype: 'success', terminal_reason: 'completed' };
      }
      lastFailed = false;
    }
  }
  const iterator = events();
  return {
    [Symbol.asyncIterator]: () => iterator,
    async interrupt() {
      started.stopped = true;
      save();
    },
  };
}
