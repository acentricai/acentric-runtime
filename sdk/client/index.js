// @acentric/client — Zero-dependency Web-standard client for Acentric /v1 APIs.

/**
 * Error thrown for all non-2xx responses from the Acentric engine.
 */
export class ApiError extends Error {
  constructor(message, { code = 'unknown', status = 0, details = undefined, issues = undefined } = {}) {
    super(message);
    this.name = 'ApiError';
    this.code = code;
    this.status = status;
    if (details !== undefined) this.details = details;
    if (issues !== undefined) this.issues = issues;
  }
}

/**
 * Canonical /v1 route table used by acentric.call(routeId, input).
 */
export const ROUTES = Object.freeze({
  'health.get': { method: 'GET', path: '/v1/health' },
  'me.get': { method: 'GET', path: '/v1/me' },

  'providers.list': { method: 'GET', path: '/v1/providers' },
  'providers.get': { method: 'GET', path: '/v1/providers/{provider}' },
  'accounts.list': { method: 'GET', path: '/v1/accounts' },
  'accounts.create': { method: 'POST', path: '/v1/accounts' },
  'accounts.get': { method: 'GET', path: '/v1/accounts/{account}' },
  'accounts.update': { method: 'PATCH', path: '/v1/accounts/{account}' },
  'accounts.delete': { method: 'DELETE', path: '/v1/accounts/{account}' },
  'signIns.start': { method: 'POST', path: '/v1/sign-ins' },
  'signIns.get': { method: 'GET', path: '/v1/sign-ins/{signIn}' },
  'signIns.complete': { method: 'POST', path: '/v1/sign-ins/{signIn}/complete' },
  'signIns.cancel': { method: 'DELETE', path: '/v1/sign-ins/{signIn}' },

  'sandboxProviders.list': { method: 'GET', path: '/v1/sandbox-providers' },
  'sandboxProviders.get': { method: 'GET', path: '/v1/sandbox-providers/{provider}' },
  'sandboxAccounts.list': { method: 'GET', path: '/v1/sandbox-accounts' },
  'sandboxAccounts.create': { method: 'POST', path: '/v1/sandbox-accounts' },
  'sandboxAccounts.get': { method: 'GET', path: '/v1/sandbox-accounts/{account}' },
  'sandboxAccounts.update': { method: 'PATCH', path: '/v1/sandbox-accounts/{account}' },
  'sandboxAccounts.delete': { method: 'DELETE', path: '/v1/sandbox-accounts/{account}' },
  'sandboxAccounts.sandboxes': { method: 'GET', path: '/v1/sandbox-accounts/{account}/sandboxes' },
  'sandboxTemplates.list': { method: 'GET', path: '/v1/sandbox-accounts/{account}/templates' },
  'sandboxTemplates.create': { method: 'POST', path: '/v1/sandbox-accounts/{account}/templates' },
  'sandboxTemplates.get': { method: 'GET', path: '/v1/sandbox-accounts/{account}/templates/{template}' },
  'sandboxTemplates.rebuild': { method: 'POST', path: '/v1/sandbox-accounts/{account}/templates/{template}/rebuild' },
  'sandboxTemplates.delete': { method: 'DELETE', path: '/v1/sandbox-accounts/{account}/templates/{template}' },
  'sandboxes.create': { method: 'POST', path: '/v1/sandboxes' },

  'machines.create': { method: 'POST', path: '/v1/machines' },
  'machines.list': { method: 'GET', path: '/v1/machines' },
  'machines.get': { method: 'GET', path: '/v1/machines/{machine}' },
  'machines.update': { method: 'PATCH', path: '/v1/machines/{machine}' },
  'machines.delete': { method: 'DELETE', path: '/v1/machines/{machine}' },
  'machines.token': { method: 'POST', path: '/v1/machines/{machine}/token' },
  'machines.start': { method: 'POST', path: '/v1/machines/{machine}/start' },
  'machines.stop': { method: 'POST', path: '/v1/machines/{machine}/stop' },
  'machines.upgrade': { method: 'POST', path: '/v1/machines/{machine}/upgrade' },
  'machines.upgradeAll': { method: 'POST', path: '/v1/machines/upgrade' },
  'machines.commands.run': { method: 'POST', path: '/v1/machines/{machine}/commands' },
  'machines.commands.list': { method: 'GET', path: '/v1/machines/{machine}/commands' },
  'machines.commands.get': { method: 'GET', path: '/v1/machines/{machine}/commands/{command}' },
  'machines.commands.stop': { method: 'POST', path: '/v1/machines/{machine}/commands/{command}/stop' },

  'agents.deploy': { method: 'POST', path: '/v1/deployments' },
  'agents.list': { method: 'GET', path: '/v1/agents' },
  'agents.get': { method: 'GET', path: '/v1/agents/{agent}' },
  'agents.activate': { method: 'PATCH', path: '/v1/agents/{agent}' },
  'agents.delete': { method: 'DELETE', path: '/v1/agents/{agent}' },
  'agents.deployments.list': { method: 'GET', path: '/v1/agents/{agent}/deployments' },
  'agents.deployments.get': { method: 'GET', path: '/v1/agents/{agent}/deployments/{deployment}' },
  'agents.deployments.code': { method: 'GET', path: '/v1/agents/{agent}/deployments/{deployment}/code' },
  'agents.secrets.list': { method: 'GET', path: '/v1/agents/{agent}/secrets' },
  'agents.secrets.set': { method: 'PUT', path: '/v1/agents/{agent}/secrets/{name}' },
  'agents.secrets.delete': { method: 'DELETE', path: '/v1/agents/{agent}/secrets/{name}' },

  'actors.create': { method: 'POST', path: '/v1/agents/{agent}/actors' },
  'actors.list': { method: 'GET', path: '/v1/actors' },
  'actors.get': { method: 'GET', path: '/v1/actors/{actor}' },
  'actors.update': { method: 'PATCH', path: '/v1/actors/{actor}' },
  'actors.delete': { method: 'DELETE', path: '/v1/actors/{actor}' },
  'actors.send': { method: 'POST', path: '/v1/actors/{actor}/inputs' },
  'actors.inputs': { method: 'GET', path: '/v1/actors/{actor}/inputs' },
  'actors.messages': { method: 'GET', path: '/v1/actors/{actor}/messages' },
  'actors.tasks': { method: 'GET', path: '/v1/actors/{actor}/tasks' },
  'actors.task': { method: 'GET', path: '/v1/actors/{actor}/tasks/{task}' },
  'actors.stopTask': { method: 'POST', path: '/v1/actors/{actor}/tasks/{task}/stop' },
  'actors.store': { method: 'GET', path: '/v1/actors/{actor}/store' },
  'actors.subagents': { method: 'GET', path: '/v1/actors/{actor}/subagents' },
  'actors.compactions': { method: 'GET', path: '/v1/actors/{actor}/compactions' },
  'actors.usage': { method: 'GET', path: '/v1/actors/{actor}/usage' },
  'actors.interrupt': { method: 'POST', path: '/v1/actors/{actor}/interrupt' },
  'actors.abort': { method: 'POST', path: '/v1/actors/{actor}/abort' },
  'actors.retry': { method: 'POST', path: '/v1/actors/{actor}/retry' },
  'actors.compact': { method: 'POST', path: '/v1/actors/{actor}/compact' },
  'actors.archive': { method: 'POST', path: '/v1/actors/{actor}/archive' },
  'actors.unarchive': { method: 'POST', path: '/v1/actors/{actor}/unarchive' },
  'actors.secrets.list': { method: 'GET', path: '/v1/actors/{actor}/secrets' },
  'actors.secrets.set': { method: 'PUT', path: '/v1/actors/{actor}/secrets/{name}' },
  'actors.secrets.delete': { method: 'DELETE', path: '/v1/actors/{actor}/secrets/{name}' },
  'actors.mcps.list': { method: 'GET', path: '/v1/actors/{actor}/mcps' },
  'actors.mcps.set': { method: 'PUT', path: '/v1/actors/{actor}/mcps/{name}' },
  'actors.mcps.delete': { method: 'DELETE', path: '/v1/actors/{actor}/mcps/{name}' },
  'actors.env.set': { method: 'PUT', path: '/v1/actors/{actor}/env/{name}' },
  'actors.env.delete': { method: 'DELETE', path: '/v1/actors/{actor}/env/{name}' },

  'usage.get': { method: 'GET', path: '/v1/usage' },
  'usage.calls': { method: 'GET', path: '/v1/usage/calls' },
  'stats.get': { method: 'GET', path: '/v1/stats' },
  'keys.create': { method: 'POST', path: '/v1/keys' },
  'keys.list': { method: 'GET', path: '/v1/keys' },
  'keys.get': { method: 'GET', path: '/v1/keys/{key}' },
  'keys.revoke': { method: 'DELETE', path: '/v1/keys/{key}' },
  'settings.search.get': { method: 'GET', path: '/v1/settings/search' },
  'settings.search.set': { method: 'PUT', path: '/v1/settings/search' },
  'settings.search.delete': { method: 'DELETE', path: '/v1/settings/search' },
  'backups.list': { method: 'GET', path: '/v1/backups' },
  'backups.create': { method: 'POST', path: '/v1/backups' },
  'backups.settings.get': { method: 'GET', path: '/v1/backups/settings' },
  'backups.settings.set': { method: 'PUT', path: '/v1/backups/settings' },
  'audit.list': { method: 'GET', path: '/v1/audit-events' },
  'updates.get': { method: 'GET', path: '/v1/updates' },
  'updates.request': { method: 'POST', path: '/v1/updates/request' },
  'updates.cancel': { method: 'DELETE', path: '/v1/updates/request' },
});

function enc(v) {
  return encodeURIComponent(String(v));
}

function buildURL(baseUrl, path, query) {
  let url = baseUrl + path;
  if (query && typeof query === 'object') {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(query)) {
      if (v === undefined || v === null || v === '') continue;
      qs.set(k, String(v));
    }
    const str = qs.toString();
    if (str) url += '?' + str;
  }
  return url;
}

function fillPath(template, params) {
  return template.replace(/\{([^}]+)\}/g, (_, key) => {
    if (!params || params[key] === undefined || params[key] === null) {
      throw new Error(`Missing required path parameter "${key}" for ${template}`);
    }
    return enc(params[key]);
  });
}

async function parseError(resp) {
  let payload = null;
  try {
    payload = await resp.json();
  } catch {
    // Non-JSON error response
  }
  const errObj = payload && typeof payload === 'object' ? payload.error : null;
  const code = errObj && typeof errObj.code === 'string' ? errObj.code : 'unknown';
  const msg = errObj && typeof errObj.message === 'string'
    ? errObj.message
    : `HTTP ${resp.status} ${resp.statusText || ''}`.trim();
  const details = errObj && errObj.details ? errObj.details : undefined;
  const issues = details && Array.isArray(details.issues) ? details.issues : undefined;
  return new ApiError(msg, { code, status: resp.status, details, issues });
}

export function createClient({ baseUrl, token, fetch: customFetch } = {}) {
  if (!baseUrl || typeof baseUrl !== 'string') {
    throw new Error('createClient requires a non-empty baseUrl');
  }
  const root = baseUrl.replace(/\/+$/, '');
  const fetchFn = customFetch || globalThis.fetch;
  if (typeof fetchFn !== 'function') {
    throw new Error('No fetch implementation available');
  }

  function makeHeaders(extra = {}) {
    const h = { ...extra };
    if (token) h.Authorization = `Bearer ${token}`;
    return h;
  }

  async function requestJSON(method, path, { query, body, signal } = {}) {
    const headers = makeHeaders();
    let payload;
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
      payload = JSON.stringify(body);
    }
    const resp = await fetchFn(buildURL(root, path, query), {
      method,
      headers,
      body: payload,
      signal,
    });
    if (!resp.ok) {
      throw await parseError(resp);
    }
    if (resp.status === 204) return undefined;
    const text = await resp.text();
    if (!text) return undefined;
    return JSON.parse(text);
  }

  async function call(routeId, input = {}) {
    const def = ROUTES[routeId];
    if (!def) {
      throw new Error(`Unknown Acentric route "${routeId}"`);
    }
    const path = fillPath(def.path, input.params);
    return requestJSON(def.method, path, {
      query: input.query,
      body: input.body,
      signal: input.signal,
    });
  }

  async function* streamActorEvents(actorId, { after, signal } = {}) {
    if (signal && signal.aborted) return;
    const headers = makeHeaders({ Accept: 'text/event-stream' });
    const query = after !== undefined && after !== null ? { after } : undefined;
    let resp;
    try {
      resp = await fetchFn(buildURL(root, `/v1/actors/${enc(actorId)}/events`, query), {
        method: 'GET',
        headers,
        signal,
      });
    } catch (err) {
      if (signal && signal.aborted) return;
      throw err;
    }
    if (!resp.ok) {
      throw await parseError(resp);
    }
    if (!resp.body) return;

    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buffer = '';
    let eventName = '';
    let dataLines = [];

    const flushFrame = () => {
      if (dataLines.length === 0) {
        eventName = '';
        return null;
      }
      const rawData = dataLines.join('\n');
      const type = eventName || 'message';
      eventName = '';
      dataLines = [];
      try {
        const parsed = JSON.parse(rawData);
        if (parsed && typeof parsed === 'object' && !parsed.type) {
          return { type, ...parsed };
        }
        return parsed;
      } catch {
        return { type, raw: rawData };
      }
    };

    try {
      while (true) {
        let chunk;
        try {
          chunk = await reader.read();
        } catch (err) {
          if (signal && signal.aborted) return;
          throw err;
        }
        if (chunk.done) break;
        buffer += decoder.decode(chunk.value, { stream: true });
        let nl;
        while ((nl = buffer.indexOf('\n')) !== -1) {
          let line = buffer.slice(0, nl);
          buffer = buffer.slice(nl + 1);
          if (line.endsWith('\r')) line = line.slice(0, -1);
          if (line === '') {
            const ev = flushFrame();
            if (ev) yield ev;
            continue;
          }
          if (line.startsWith(':')) continue; // keepalive comment
          if (line.startsWith('event:')) {
            eventName = line.slice(6).trim();
          } else if (line.startsWith('data:')) {
            dataLines.push(line.slice(5).trimStart());
          }
        }
      }
      const tail = flushFrame();
      if (tail) yield tail;
    } finally {
      try {
        await reader.cancel();
      } catch {
        // ignore cancel error
      }
    }
  }

  const agents = {
    deploy: (body, opts) => requestJSON('POST', '/v1/deployments', { body, ...opts }),
    list: (query, opts) => requestJSON('GET', '/v1/agents', { query, ...opts }),
    get: (agent, opts) => requestJSON('GET', `/v1/agents/${enc(agent)}`, opts),
    activate: (agent, activeVersion, opts) => requestJSON('PATCH', `/v1/agents/${enc(agent)}`, { body: { activeVersion }, ...opts }),
    delete: (agent, { force, signal } = {}) => requestJSON('DELETE', `/v1/agents/${enc(agent)}`, { query: force ? { force: true } : undefined, signal }),
    deployments: {
      list: (agent, query, opts) => requestJSON('GET', `/v1/agents/${enc(agent)}/deployments`, { query, ...opts }),
      get: (agent, deployment, opts) => requestJSON('GET', `/v1/agents/${enc(agent)}/deployments/${enc(deployment)}`, opts),
      code: (agent, deployment, opts) => requestJSON('GET', `/v1/agents/${enc(agent)}/deployments/${enc(deployment)}/code`, opts),
    },
    secrets: {
      list: (agent, opts) => requestJSON('GET', `/v1/agents/${enc(agent)}/secrets`, opts),
      set: (agent, name, value, opts) => requestJSON('PUT', `/v1/agents/${enc(agent)}/secrets/${enc(name)}`, { body: { value }, ...opts }),
      delete: (agent, name, opts) => requestJSON('DELETE', `/v1/agents/${enc(agent)}/secrets/${enc(name)}`, opts),
    },
  };

  const actors = {
    create: (agent, body, opts) => requestJSON('POST', `/v1/agents/${enc(agent)}/actors`, { body, ...opts }),
    list: (query, opts) => requestJSON('GET', '/v1/actors', { query, ...opts }),
    get: (actor, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}`, opts),
    update: (actor, body, opts) => requestJSON('PATCH', `/v1/actors/${enc(actor)}`, { body, ...opts }),
    delete: (actor, { force, signal } = {}) => requestJSON('DELETE', `/v1/actors/${enc(actor)}`, { query: force ? { force: true } : undefined, signal }),
    send: (actor, type, payload, { externalId, quiet, signal } = {}) =>
      requestJSON('POST', `/v1/actors/${enc(actor)}/inputs`, {
        body: { type, payload, ...(externalId !== undefined ? { externalId } : {}), ...(quiet !== undefined ? { quiet } : {}) },
        signal,
      }),
    inputs: (actor, query, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/inputs`, { query, ...opts }),
    messages: (actor, query, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/messages`, { query, ...opts }),
    events: (actor, opts) => streamActorEvents(actor, opts),
    blob: async (actor, digest, { signal } = {}) => {
      const resp = await fetchFn(buildURL(root, `/v1/actors/${enc(actor)}/blobs/${enc(digest)}`), {
        method: 'GET',
        headers: makeHeaders(),
        signal,
      });
      if (!resp.ok) throw await parseError(resp);
      const buf = new Uint8Array(await resp.arrayBuffer());
      return { bytes: buf, mediaType: resp.headers.get('content-type') || 'application/octet-stream' };
    },
    tasks: (actor, query, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/tasks`, { query, ...opts }),
    task: (actor, taskId, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/tasks/${enc(taskId)}`, opts),
    stopTask: (actor, taskId, opts) => requestJSON('POST', `/v1/actors/${enc(actor)}/tasks/${enc(taskId)}/stop`, opts),
    store: (actor, query, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/store`, { query, ...opts }),
    subagents: (actor, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/subagents`, opts),
    compactions: (actor, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/compactions`, opts),
    usage: (actor, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/usage`, opts),
    interrupt: (actor, opts) => requestJSON('POST', `/v1/actors/${enc(actor)}/interrupt`, opts),
    abort: (actor, opts) => requestJSON('POST', `/v1/actors/${enc(actor)}/abort`, opts),
    retry: (actor, opts) => requestJSON('POST', `/v1/actors/${enc(actor)}/retry`, opts),
    compact: (actor, opts) => requestJSON('POST', `/v1/actors/${enc(actor)}/compact`, opts),
    archive: (actor, opts) => requestJSON('POST', `/v1/actors/${enc(actor)}/archive`, opts),
    unarchive: (actor, opts) => requestJSON('POST', `/v1/actors/${enc(actor)}/unarchive`, opts),
    secrets: {
      list: (actor, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/secrets`, opts),
      set: (actor, name, value, opts) => requestJSON('PUT', `/v1/actors/${enc(actor)}/secrets/${enc(name)}`, { body: { value }, ...opts }),
      delete: (actor, name, opts) => requestJSON('DELETE', `/v1/actors/${enc(actor)}/secrets/${enc(name)}`, opts),
    },
    mcps: {
      list: (actor, opts) => requestJSON('GET', `/v1/actors/${enc(actor)}/mcps`, opts),
      set: (actor, name, body, opts) => requestJSON('PUT', `/v1/actors/${enc(actor)}/mcps/${enc(name)}`, { body, ...opts }),
      delete: (actor, name, opts) => requestJSON('DELETE', `/v1/actors/${enc(actor)}/mcps/${enc(name)}`, opts),
    },
    env: {
      set: (actor, name, value, opts) => requestJSON('PUT', `/v1/actors/${enc(actor)}/env/${enc(name)}`, { body: { value }, ...opts }),
      delete: (actor, name, opts) => requestJSON('DELETE', `/v1/actors/${enc(actor)}/env/${enc(name)}`, opts),
    },
  };

  return {
    call,
    health: (opts) => requestJSON('GET', '/v1/health', opts),
    me: (opts) => requestJSON('GET', '/v1/me', opts),

    providers: {
      list: (opts) => requestJSON('GET', '/v1/providers', opts),
      get: (provider, opts) => requestJSON('GET', `/v1/providers/${enc(provider)}`, opts),
    },
    accounts: {
      list: (query, opts) => requestJSON('GET', '/v1/accounts', { query, ...opts }),
      create: (body, opts) => requestJSON('POST', '/v1/accounts', { body, ...opts }),
      get: (account, opts) => requestJSON('GET', `/v1/accounts/${enc(account)}`, opts),
      update: (account, body, opts) => requestJSON('PATCH', `/v1/accounts/${enc(account)}`, { body, ...opts }),
      delete: (account, opts) => requestJSON('DELETE', `/v1/accounts/${enc(account)}`, opts),
    },
    signIns: {
      start: (body, opts) => requestJSON('POST', '/v1/sign-ins', { body, ...opts }),
      get: (id, opts) => requestJSON('GET', `/v1/sign-ins/${enc(id)}`, opts),
      complete: (id, body, opts) => requestJSON('POST', `/v1/sign-ins/${enc(id)}/complete`, { body, ...opts }),
      cancel: (id, opts) => requestJSON('DELETE', `/v1/sign-ins/${enc(id)}`, opts),
    },
    sandboxProviders: {
      list: (opts) => requestJSON('GET', '/v1/sandbox-providers', opts),
      get: (provider, opts) => requestJSON('GET', `/v1/sandbox-providers/${enc(provider)}`, opts),
    },
    sandboxAccounts: {
      list: (query, opts) => requestJSON('GET', '/v1/sandbox-accounts', { query, ...opts }),
      create: (body, opts) => requestJSON('POST', '/v1/sandbox-accounts', { body, ...opts }),
      get: (account, opts) => requestJSON('GET', `/v1/sandbox-accounts/${enc(account)}`, opts),
      update: (account, body, opts) => requestJSON('PATCH', `/v1/sandbox-accounts/${enc(account)}`, { body, ...opts }),
      delete: (account, opts) => requestJSON('DELETE', `/v1/sandbox-accounts/${enc(account)}`, opts),
      sandboxes: (account, opts) => requestJSON('GET', `/v1/sandbox-accounts/${enc(account)}/sandboxes`, opts),
      templates: {
        list: (account, opts) => requestJSON('GET', `/v1/sandbox-accounts/${enc(account)}/templates`, opts),
        create: (account, body, opts) => requestJSON('POST', `/v1/sandbox-accounts/${enc(account)}/templates`, { body, ...opts }),
        get: (account, tpl, opts) => requestJSON('GET', `/v1/sandbox-accounts/${enc(account)}/templates/${enc(tpl)}`, opts),
        rebuild: (account, tpl, opts) => requestJSON('POST', `/v1/sandbox-accounts/${enc(account)}/templates/${enc(tpl)}/rebuild`, opts),
        delete: (account, tpl, opts) => requestJSON('DELETE', `/v1/sandbox-accounts/${enc(account)}/templates/${enc(tpl)}`, opts),
      },
    },
    sandboxes: {
      create: (body, opts) => requestJSON('POST', '/v1/sandboxes', { body, ...opts }),
    },
    machines: {
      create: (body, opts) => requestJSON('POST', '/v1/machines', { body, ...opts }),
      list: (query, opts) => requestJSON('GET', '/v1/machines', { query, ...opts }),
      get: (machine, opts) => requestJSON('GET', `/v1/machines/${enc(machine)}`, opts),
      update: (machine, body, opts) => requestJSON('PATCH', `/v1/machines/${enc(machine)}`, { body, ...opts }),
      delete: (machine, { force, signal } = {}) =>
        requestJSON('DELETE', `/v1/machines/${enc(machine)}`, { query: force ? { force: true } : undefined, signal }),
      token: (machine, opts) => requestJSON('POST', `/v1/machines/${enc(machine)}/token`, opts),
      start: (machine, body, opts) => requestJSON('POST', `/v1/machines/${enc(machine)}/start`, { body, ...opts }),
      stop: (machine, opts) => requestJSON('POST', `/v1/machines/${enc(machine)}/stop`, opts),
      upgrade: (machine, opts) => requestJSON('POST', `/v1/machines/${enc(machine)}/upgrade`, opts),
      upgradeAll: (opts) => requestJSON('POST', '/v1/machines/upgrade', opts),
      commands: {
        run: (machine, body, opts) => requestJSON('POST', `/v1/machines/${enc(machine)}/commands`, { body, ...opts }),
        list: (machine, query, opts) => requestJSON('GET', `/v1/machines/${enc(machine)}/commands`, { query, ...opts }),
        get: (machine, cmd, opts) => requestJSON('GET', `/v1/machines/${enc(machine)}/commands/${enc(cmd)}`, opts),
        stop: (machine, cmd, opts) => requestJSON('POST', `/v1/machines/${enc(machine)}/commands/${enc(cmd)}/stop`, opts),
      },
      files: {
        read: async (machine, path, { from, max, signal } = {}) => {
          const resp = await fetchFn(buildURL(root, `/v1/machines/${enc(machine)}/files`, { path, from, max }), {
            method: 'GET',
            headers: makeHeaders(),
            signal,
          });
          if (!resp.ok) throw await parseError(resp);
          const bytes = new Uint8Array(await resp.arrayBuffer());
          const totalSize = Number(resp.headers.get('x-file-size') || bytes.byteLength);
          return { bytes, totalSize };
        },
        write: async (machine, path, data, { from, signal } = {}) => {
          const payload = typeof data === 'string' ? new TextEncoder().encode(data) : data;
          const resp = await fetchFn(buildURL(root, `/v1/machines/${enc(machine)}/files`, { path, from }), {
            method: 'PUT',
            headers: makeHeaders({ 'Content-Type': 'application/octet-stream' }),
            body: payload,
            signal,
          });
          if (!resp.ok) throw await parseError(resp);
          return resp.json();
        },
      },
    },
    agents,
    actors,
    agent(name) {
      return {
        name,
        get: (opts) => agents.get(name, opts),
        activate: (version, opts) => agents.activate(name, version, opts),
        delete: (opts) => agents.delete(name, opts),
        deployments: {
          list: (query, opts) => agents.deployments.list(name, query, opts),
          get: (deployment, opts) => agents.deployments.get(name, deployment, opts),
          code: (deployment, opts) => agents.deployments.code(name, deployment, opts),
        },
        secrets: {
          list: (opts) => agents.secrets.list(name, opts),
          set: (secretName, value, opts) => agents.secrets.set(name, secretName, value, opts),
          delete: (secretName, opts) => agents.secrets.delete(name, secretName, opts),
        },
        createActor: (body, opts) => actors.create(name, body, opts),
        listActors: (query, opts) => actors.list({ ...(query || {}), agent: name }, opts),
        send: (actorId, type, payload, opts) => actors.send(actorId, type, payload, opts),
      };
    },

    usage: {
      get: (query, opts) => requestJSON('GET', '/v1/usage', { query, ...opts }),
      calls: (query, opts) => requestJSON('GET', '/v1/usage/calls', { query, ...opts }),
    },
    stats: {
      get: (opts) => requestJSON('GET', '/v1/stats', opts),
    },
    keys: {
      create: (body, opts) => requestJSON('POST', '/v1/keys', { body, ...opts }),
      list: (query, opts) => requestJSON('GET', '/v1/keys', { query, ...opts }),
      get: (id, opts) => requestJSON('GET', `/v1/keys/${enc(id)}`, opts),
      revoke: (id, opts) => requestJSON('DELETE', `/v1/keys/${enc(id)}`, opts),
    },
    settings: {
      search: {
        get: (opts) => requestJSON('GET', '/v1/settings/search', opts),
        set: (body, opts) => requestJSON('PUT', '/v1/settings/search', { body, ...opts }),
        delete: (opts) => requestJSON('DELETE', '/v1/settings/search', opts),
      },
    },
    backups: {
      list: (opts) => requestJSON('GET', '/v1/backups', opts),
      create: (opts) => requestJSON('POST', '/v1/backups', opts),
      settings: (opts) => requestJSON('GET', '/v1/backups/settings', opts),
      configure: (body, opts) => requestJSON('PUT', '/v1/backups/settings', { body, ...opts }),
    },
    audit: {
      list: (query, opts) => requestJSON('GET', '/v1/audit-events', { query, ...opts }),
    },
    updates: {
      get: (query, opts) => requestJSON('GET', '/v1/updates', { query, ...opts }),
      request: (body, opts) => requestJSON('POST', '/v1/updates/request', { body, ...opts }),
      cancel: (opts) => requestJSON('DELETE', '/v1/updates/request', opts),
    },
  };
}
