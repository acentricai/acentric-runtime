// Trusted host worker running inside workerd (Bundle Protocol v1).
// Multiplexes inspect/call/cancel/secret/file/ping over one WebSocket with 256 KiB chunking,
// and propagates AbortSignal cancellation into each call via CallHost.cancelled().

import { RpcTarget } from 'cloudflare:workers';
import SHIM from './shim.txt';

const PART = 256 * 1024;

const codes = new Map();
const loaded = new Set();
const ready = new Set();
const warming = new Map();
const generations = new Map();

let loading = 0;
const queue = [];

async function gated(limit, work) {
  if (loading >= limit) await new Promise((resolve) => queue.push(resolve));
  loading += 1;
  try {
    return await work();
  } finally {
    loading -= 1;
    queue.shift()?.();
  }
}

function load(env, key) {
  const generation = generations.get(key) ?? 0;
  const worker = env.LOADER.get(`${key}:${generation}`, () => {
    const code = codes.get(key);
    if (code === undefined) {
      generations.set(key, generation + 1);
      loaded.delete(key);
      throw new Error(`this process does not hold the code of ${key}`);
    }
    codes.delete(key);
    loaded.add(key);
    return {
      compatibilityDate: env.COMPATIBILITY_DATE,
      compatibilityFlags: ['no_nodejs_compat', 'no_nodejs_compat_v2'],
      mainModule: 'shim.js',
      modules: { 'shim.js': SHIM, '__agent__.js': code },
      env: {},
      globalOutbound: env.NET,
    };
  });
  return { worker, generation };
}

class CallHost extends RpcTarget {
  #connection;
  #id;
  #cancelPromise;

  constructor(connection, id, cancelPromise) {
    super();
    this.#connection = connection;
    this.#id = id;
    this.#cancelPromise = cancelPromise;
  }

  secret(name) {
    return this.#connection.ask(this.#id, 'secret', { name });
  }

  file(request) {
    return this.#connection.ask(this.#id, 'file', { request });
  }

  cancelled() {
    return this.#cancelPromise;
  }
}

class Connection {
  #socket;
  #env;
  #parts = [];
  #calls = new Map();
  #asked = new Map();
  #sid = 0;

  constructor(socket, env) {
    this.#socket = socket;
    this.#env = env;
  }

  send(message) {
    const text = JSON.stringify(message);
    if (text.length <= PART) return this.#socket.send(text);
    for (let at = 0; at < text.length; ) {
      let end = Math.min(at + PART, text.length);
      if (end < text.length) {
        const code = text.charCodeAt(end - 1);
        if (code >= 0xd800 && code <= 0xdbff) end -= 1;
      }
      const t = end >= text.length ? 'last' : 'part';
      this.#socket.send(JSON.stringify({ t, d: text.slice(at, end) }));
      at = end;
    }
  }

  receive(data) {
    let message = JSON.parse(data);
    if (message.t === 'part') return void this.#parts.push(message.d);
    if (message.t === 'last') {
      this.#parts.push(message.d);
      const text = this.#parts.join('');
      this.#parts = [];
      message = JSON.parse(text);
      // RPC can serialize at most 32 MiB. A Response transfers its body as a
      // stream, leaving room for clips up to the inline audio limit.
      if (message.t === 'call' && message.op?.op === 'input.handle' && text.length >= 16 * 1024 * 1024) {
        message.op = Response.json(message.op);
      }
    }
    switch (message.t) {
      case 'ping':
        return this.send({
          t: 'pong',
          n: message.n,
          loaded: loaded.size,
          loading,
          queued: queue.length,
        });
      case 'call':
      case 'inspect':
        return void this.#start(message);
      case 'cancel':
        return this.#cancel(message.id);
      case 'secret':
      case 'file': {
        const key = `${message.id}/${message.sid}`;
        const waiting = this.#asked.get(key);
        this.#asked.delete(key);
        return waiting?.resolve(
          message.error === undefined ? { value: message.value } : { error: message.error },
        );
      }
      default:
        return undefined;
    }
  }

  ask(id, t, body) {
    if (!this.#calls.has(id)) {
      return { error: { name: 'AbortError', message: 'the call is over' } };
    }
    const sid = ++this.#sid;
    return new Promise((resolve) => {
      this.#asked.set(`${id}/${sid}`, { id, resolve });
      this.send({ t, id, sid, ...body });
    });
  }

  #cancel(id) {
    const entry = this.#calls.get(id);
    if (!entry) return;
    this.#calls.delete(id);
    entry.resolveCancel({ aborted: true });
    for (const [key, waiting] of this.#asked) {
      if (waiting.id !== id) continue;
      this.#asked.delete(key);
      waiting.resolve({ error: { name: 'AbortError', message: 'the call was stopped' } });
    }
  }

  closed() {
    for (const id of Array.from(this.#calls.keys())) this.#cancel(id);
  }

  async #warm(worker, key) {
    let warm = warming.get(key);
    if (warm === undefined) {
      warm = gated(Number(this.#env.LOAD_CONCURRENCY), () => worker.getEntrypoint().ready())
        .then(
          () => void ready.add(key),
          () => {},
        )
        .finally(() => {
          warming.delete(key);
          this.send({ t: 'loaded', key, loading, queued: queue.length });
        });
      warming.set(key, warm);
    }
    await warm;
  }

  async #start({ t, id, key, code, op, context }) {
    if (code !== undefined && !loaded.has(key)) codes.set(key, code);
    if (!loaded.has(key) && !codes.has(key)) return this.send({ t: 'needCode', id });
    const { worker, generation } = load(this.#env, key);

    let resolveCancel;
    const cancelPromise = new Promise((resolve) => {
      resolveCancel = resolve;
    });
    const call = { resolveCancel };
    this.#calls.set(id, call);

    try {
      if (!ready.has(key)) {
        await this.#warm(worker, key);
        if (this.#calls.get(id) !== call) return this.send({ t: 'result', id, result: null });
      }
      const entrypoint = worker.getEntrypoint();
      const result =
        t === 'inspect'
          ? await entrypoint.describe()
          : await entrypoint.call(op, context, new CallHost(this, id, cancelPromise));
      this.send({ t: 'result', id, result: result instanceof Response ? await result.json() : result });
    } catch (error) {
      if ((generations.get(key) ?? 0) !== generation) return this.send({ t: 'needCode', id });
      const unloadable =
        t === 'inspect' ||
        (await worker
          .getEntrypoint()
          .describe()
          .then(
            () => false,
            () => true,
          ));
      this.send({
        t: 'failed',
        id,
        load: unloadable,
        message: error instanceof Error ? error.message : String(error),
      });
    } finally {
      if (this.#calls.get(id) === call) {
        this.#calls.delete(id);
        resolveCancel({ aborted: false });
      }
    }
  }
}

export default {
  fetch(request, env) {
    const url = new URL(request.url);
    if (url.searchParams.get('token') !== env.TOKEN) return new Response('no', { status: 403 });
    if (request.headers.get('upgrade') !== 'websocket') return new Response('no', { status: 426 });
    const [client, server] = Object.values(new WebSocketPair());
    server.accept();
    const connection = new Connection(server, env);
    server.addEventListener('message', (event) => connection.receive(event.data));
    server.addEventListener('close', () => connection.closed());
    server.addEventListener('error', () => connection.closed());
    return new Response(null, { status: 101, webSocket: client });
  },
};
