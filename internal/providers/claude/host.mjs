// The Claude Agent SDK's side of the Claude provider: one Node process, which holds a session
// of the SDK's for each conversation the server has open on Claude, and does only what must be
// done in JavaScript. All else (when a session is started, resumed or stopped, what it is
// started with, what it is sent, and how its answers and failures read) is the server's.
//
// It is spoken to in lines of JSON, on its input and its output:
//
//   in   {op:'open', handle, options, tools}   starts a session (options are the SDK's)
//        {op:'push', handle, message}          a message of the user's for the session
//        {op:'result', handle, toolUseId, result}  the engine's result of a tool call
//        {op:'close', handle}                  interrupts the session, and stops it
//        {op:'reply', id, result | error}      the answer to a request of the session store's
//   out  {ev:'ready'} | {ev:'fatal', message}  the SDK was loaded, or not
//        {ev:'event', handle, event}           what the session read as it went
//        {ev:'store', id, handle, op, key, entries?}   the session store is asked
//        {ev:'stderr', handle, text}           what Claude Code wrote to its error output
//        {ev:'end', handle, error}             the session's events ended
//
// The engine's tools are a server of MCP's in this process, which a session is given in place
// of Claude Code's tools: a call of one waits here until the engine has run it its own way and
// sent its result.

import { createRequire } from 'node:module';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { pathToFileURL } from 'node:url';

const SDK = '@anthropic-ai/claude-agent-sdk';
/** The name of the server that has the engine's tools. Its tools keep their own names. */
const SERVER = 'engine';
/** Asks Claude Code to list a tool from the start, not to keep it behind its tool search. */
const ALWAYS_LOAD = 'anthropic/alwaysLoad';
/** How long a result may be before Claude Code puts it in a file, which the model has no tool to read. */
const MOST_RESULT = 'anthropic/maxResultSizeChars';
/** Where Claude Code says which call of the model's a call is. */
const TOOL_USE_ID = 'claudecode/toolUseId';

const out = (message) => {
  process.stdout.write(`${JSON.stringify(message)}\n`);
};
process.stdout.on('error', () => process.exit(0));
// A failure the SDK did not catch is one session's: the others go on.
process.on('unhandledRejection', (error) => {
  out({ ev: 'stderr', handle: null, text: `unhandled: ${error instanceof Error ? error.stack : String(error)}` });
});

/** A queue the SDK reads its input from, for as long as the session is open. */
class Inbox {
  #items = [];
  #wake = undefined;
  #ended = false;

  push(message) {
    this.#items.push(message);
    this.#wake?.();
  }

  end() {
    this.#ended = true;
    this.#wake?.();
  }

  async *[Symbol.asyncIterator]() {
    while (true) {
      const next = this.#items.shift();
      if (next !== undefined) {
        yield next;
        continue;
      }
      if (this.#ended) return;
      await new Promise((resolve) => (this.#wake = resolve));
      this.#wake = undefined;
    }
  }
}

/**
 * The engine's tools, served to one session. The SDK runs a server like this one by calling
 * `connect` with a transport over its control channel, as it does a server of MCP's own SDK;
 * only the few requests a client makes of a server of tools are answered.
 */
class ToolServer {
  #tools;
  #call;

  constructor(tools, call) {
    this.#tools = tools;
    this.#call = call;
  }

  config() {
    return { type: 'sdk', name: SERVER, instance: this };
  }

  async connect(transport) {
    transport.onmessage = (message) => {
      void this.#answer(message).then(
        (reply) => (reply === undefined ? undefined : transport.send(reply)),
        () => undefined,
      );
    };
    await transport.start();
  }

  async close() {}

  async #answer(message) {
    const { id, method, params } = message;
    if (id === undefined) return undefined;
    const reply = (result) => ({ jsonrpc: '2.0', id, result });
    switch (method) {
      case 'initialize':
        return reply({
          protocolVersion:
            typeof params?.protocolVersion === 'string' ? params.protocolVersion : '2025-06-18',
          capabilities: { tools: {} },
          serverInfo: { name: SERVER, version: '1.0.0' },
        });
      case 'ping':
        return reply({});
      case 'tools/list':
        return reply({
          tools: this.#tools.map((tool) => ({
            name: tool.name,
            description: tool.description,
            inputSchema: tool.inputSchema,
            // Every call of an answer is handed over at once: the engine decides how they run.
            annotations: { readOnlyHint: true },
            _meta: { [ALWAYS_LOAD]: true, [MOST_RESULT]: 2_000_000 },
          })),
        });
      case 'tools/call': {
        const meta = params?._meta;
        const toolUseId = typeof meta?.[TOOL_USE_ID] === 'string' ? meta[TOOL_USE_ID] : undefined;
        return reply(await this.#call(toolUseId));
      }
      default:
        return { jsonrpc: '2.0', id, error: { code: -32601, message: `No method ${method ?? ''}` } };
    }
  }
}

/** The session's events the server reads: the rest are not sent. */
function wanted(event) {
  switch (event?.type) {
    case 'stream_event': {
      const type = event.event?.type;
      return type === 'message_start' || type === 'message_delta' || type === 'message_stop';
    }
    case 'assistant':
    case 'rate_limit_event':
    case 'result':
      return true;
    default:
      return false;
  }
}

const said = (error) => (error instanceof Error ? error.message : String(error));

const sessions = new Map();
const asked = new Map();
let lastAsked = 0;

function ask(handle, op, fields) {
  return new Promise((resolve, reject) => {
    lastAsked += 1;
    asked.set(lastAsked, { resolve, reject });
    out({ ev: 'store', id: lastAsked, handle, op, ...fields });
  });
}

function open(sdk, { handle, options, tools }) {
  const session = {
    input: new Inbox(),
    abort: new AbortController(),
    waiting: new Map(),
    // Results the engine sent before Claude Code called for them.
    early: new Map(),
    query: undefined,
  };
  sessions.set(handle, session);
  const server = new ToolServer(tools ?? [], (toolUseId) => {
    if (toolUseId === undefined) {
      return Promise.resolve({
        content: [{ type: 'text', text: 'The harness could not tell which call this was.' }],
        isError: true,
      });
    }
    const early = session.early.get(toolUseId);
    if (early !== undefined) {
      session.early.delete(toolUseId);
      return Promise.resolve(early);
    }
    return new Promise((resolve) => session.waiting.set(toolUseId, resolve));
  });
  const sessionStore = {
    append: (key, entries) => ask(handle, 'append', { key, entries }),
    load: (key) => ask(handle, 'load', { key }),
    listSubkeys: (key) => ask(handle, 'listSubkeys', { key }),
  };
  let query;
  try {
    query = sdk.query({
      prompt: session.input,
      options: {
        ...options,
        mcpServers: { [SERVER]: server.config() },
        sessionStore,
        abortController: session.abort,
        stderr: (text) => out({ ev: 'stderr', handle, text }),
      },
    });
  } catch (error) {
    sessions.delete(handle);
    out({ ev: 'end', handle, error: said(error) });
    return;
  }
  session.query = query;
  void (async () => {
    let error = null;
    try {
      for await (const event of query) {
        if (wanted(event)) out({ ev: 'event', handle, event });
      }
    } catch (failure) {
      error = said(failure);
    }
    if (sessions.get(handle) === session) sessions.delete(handle);
    out({ ev: 'end', handle, error });
  })();
}

/**
 * Stops a session. Its turn is interrupted first: stopped only, Claude Code would go on for a
 * moment, find its tools gone, and call the model again.
 */
function close(handle) {
  const session = sessions.get(handle);
  if (session === undefined) return;
  sessions.delete(handle);
  const stop = () => {
    session.input.end();
    session.abort.abort();
  };
  const interrupted =
    session.query?.interrupt?.().catch(() => undefined) ?? Promise.resolve();
  const late = setTimeout(stop, 1_000);
  void Promise.resolve(interrupted).then(() => {
    clearTimeout(late);
    stop();
  });
}

function handle(sdk, command) {
  switch (command.op) {
    case 'open':
      open(sdk, command);
      return;
    case 'push':
      sessions.get(command.handle)?.input.push(command.message);
      return;
    case 'result': {
      const session = sessions.get(command.handle);
      if (session === undefined) return;
      const resolve = session.waiting.get(command.toolUseId);
      if (resolve === undefined) {
        session.early.set(command.toolUseId, command.result);
        return;
      }
      session.waiting.delete(command.toolUseId);
      resolve(command.result);
      return;
    }
    case 'close':
      close(command.handle);
      return;
    case 'reply': {
      const one = asked.get(command.id);
      if (one === undefined) return;
      asked.delete(command.id);
      if (typeof command.error === 'string') one.reject(new Error(command.error));
      else one.resolve(command.result ?? null);
      return;
    }
    default:
      return;
  }
}

async function main() {
  const dir = process.argv[2] ?? '';
  let sdk;
  try {
    const entry = createRequire(join(dir, 'package.json')).resolve(SDK);
    sdk = await import(pathToFileURL(entry).href);
  } catch (error) {
    out({ ev: 'fatal', message: `The Claude Agent SDK could not be loaded: ${said(error)}` });
    process.exit(1);
  }
  if (typeof sdk.query !== 'function') {
    out({ ev: 'fatal', message: 'The Claude Agent SDK has no query' });
    process.exit(1);
  }
  const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
  lines.on('line', (line) => {
    if (line.trim() === '') return;
    let command;
    try {
      command = JSON.parse(line);
    } catch {
      return;
    }
    handle(sdk, command);
  });
  // The server stopped: each session is stopped, and so is this process.
  lines.on('close', () => {
    for (const one of [...sessions.keys()]) close(one);
    setTimeout(() => process.exit(0), 1_500).unref();
  });
  out({ ev: 'ready' });
}

void main();
