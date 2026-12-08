import type { Agent, CreateActorOf, InputsOf } from '../agent/index.js';

export type ErrorCode =
  | 'invalid_request'
  | 'unauthorized'
  | 'forbidden'
  | 'not_found'
  | 'conflict'
  | 'name_taken'
  | 'provider_failed'
  | 'unavailable'
  | 'unsupported_protocol'
  | 'invalid_agent'
  | 'unsupported_feature'
  | 'invalid_configuration'
  | 'actor_busy'
  | 'actor_archived'
  | 'unknown_input'
  | 'invalid_input'
  | 'machine_offline'
  | 'machine_refused'
  | 'sandbox_provider_error'
  | 'too_large'
  | 'internal'
  | 'unknown';

export class ApiError extends Error {
  readonly code: ErrorCode;
  readonly status: number;
  readonly details?: Record<string, unknown>;
  readonly issues?: readonly { message: string; path?: readonly (string | number)[] }[];
  constructor(
    message: string,
    opts?: {
      code?: ErrorCode;
      status?: number;
      details?: Record<string, unknown>;
      issues?: readonly { message: string; path?: readonly (string | number)[] }[];
    },
  );
}

export interface ClientOptions {
  baseUrl: string;
  token?: string;
  fetch?: typeof globalThis.fetch;
}

export interface RequestOptions {
  signal?: AbortSignal;
}

export interface SendInputOptions extends RequestOptions {
  externalId?: string;
  quiet?: boolean;
}

export interface ActorEvent {
  type: 'message' | 'status' | string;
  seq?: number;
  status?: 'idle' | 'working' | 'archived';
  entry?: Record<string, unknown>;
  [key: string]: unknown;
}

export interface RouteCallInput {
  params?: Record<string, string | number>;
  query?: Record<string, string | number | boolean | undefined | null>;
  body?: unknown;
  signal?: AbortSignal;
}

export const ROUTES: Readonly<Record<string, { readonly method: string; readonly path: string }>>;
export type RouteId = keyof typeof ROUTES;

export interface TypedAgentHandle<A extends Agent<any, any, any, any, any>> {
  readonly name: string;
  get(opts?: RequestOptions): Promise<Record<string, unknown>>;
  activate(version: number, opts?: RequestOptions): Promise<Record<string, unknown>>;
  delete(opts?: { force?: boolean; signal?: AbortSignal }): Promise<void>;
  deployments: {
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
    get(deployment: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    code(deployment: string, opts?: RequestOptions): Promise<{ code: string }>;
  };
  secrets: {
    list(opts?: RequestOptions): Promise<{ items: { name: string; updatedAt: number }[] }>;
    set(name: string, value: string, opts?: RequestOptions): Promise<void>;
    delete(name: string, opts?: RequestOptions): Promise<void>;
  };
  createActor(
    body: CreateActorOf<A> & { name?: string; externalId?: string; version?: number; accounts?: Record<string, string> },
    opts?: RequestOptions,
  ): Promise<{ actor: { id: string; [key: string]: unknown }; created: boolean }>;
  listActors(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
  send<K extends keyof InputsOf<A> & string>(
    actorId: string,
    type: K,
    payload: InputsOf<A>[K],
    opts?: SendInputOptions,
  ): Promise<{ input: Record<string, unknown>; created: boolean }>;
}

export interface AcentricClient {
  call<T = unknown>(routeId: RouteId | string, input?: RouteCallInput): Promise<T>;
  health(opts?: RequestOptions): Promise<{ ok: boolean; version: string; channel: string }>;
  me(opts?: RequestOptions): Promise<Record<string, unknown>>;

  providers: {
    list(opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    get(provider: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
  };
  accounts: {
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
    create(body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    get(account: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    update(account: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    delete(account: string, opts?: RequestOptions): Promise<void>;
  };
  signIns: {
    start(body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    get(id: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    complete(id: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    cancel(id: string, opts?: RequestOptions): Promise<void>;
  };
  sandboxProviders: {
    list(opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    get(provider: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
  };
  sandboxAccounts: {
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    create(body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    get(account: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    update(account: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    delete(account: string, opts?: RequestOptions): Promise<void>;
    sandboxes(account: string, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    templates: {
      list(account: string, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
      create(account: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
      get(account: string, tpl: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
      rebuild(account: string, tpl: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
      delete(account: string, tpl: string, opts?: RequestOptions): Promise<void>;
    };
  };
  sandboxes: {
    create(body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
  };
  machines: {
    create(body: { name: string; agents?: '*' | string[] }, opts?: RequestOptions): Promise<{ machine: Record<string, unknown>; token: string; expiresAt: number }>;
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    get(machine: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    update(machine: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    delete(machine: string, opts?: { force?: boolean; signal?: AbortSignal }): Promise<void>;
    token(machine: string, opts?: RequestOptions): Promise<{ machine: Record<string, unknown>; token: string; expiresAt: number }>;
    start(machine: string, body?: { wait?: number }, opts?: RequestOptions): Promise<Record<string, unknown>>;
    stop(machine: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    upgrade(machine: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    upgradeAll(opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    commands: {
      run(machine: string, body: { command: string; cwd?: string; timeout?: number; wait?: number }, opts?: RequestOptions): Promise<Record<string, unknown>>;
      list(machine: string, query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
      get(machine: string, command: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
      stop(machine: string, command: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    };
    files: {
      read(machine: string, path: string, opts?: { from?: number; max?: number; signal?: AbortSignal }): Promise<{ bytes: Uint8Array; totalSize: number }>;
      write(machine: string, path: string, data: Uint8Array | string, opts?: { from?: number; signal?: AbortSignal }): Promise<{ path: string; size: number }>;
    };
  };
  agents: {
    deploy(body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
    get(agent: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    activate(agent: string, version: number, opts?: RequestOptions): Promise<Record<string, unknown>>;
    delete(agent: string, opts?: { force?: boolean; signal?: AbortSignal }): Promise<void>;
    deployments: {
      list(agent: string, query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
      get(agent: string, deployment: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
      code(agent: string, deployment: string, opts?: RequestOptions): Promise<{ code: string }>;
    };
    secrets: {
      list(agent: string, opts?: RequestOptions): Promise<{ items: { name: string; updatedAt: number }[] }>;
      set(agent: string, name: string, value: string, opts?: RequestOptions): Promise<void>;
      delete(agent: string, name: string, opts?: RequestOptions): Promise<void>;
    };
  };
  actors: {
    create(agent: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<{ actor: { id: string; [key: string]: unknown }; created: boolean }>;
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
    get(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    update(actor: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    delete(actor: string, opts?: { force?: boolean; signal?: AbortSignal }): Promise<void>;
    send(actor: string, type: string, payload: unknown, opts?: SendInputOptions): Promise<{ input: Record<string, unknown>; created: boolean }>;
    inputs(actor: string, query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    messages(actor: string, query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
    events(actor: string, opts?: { after?: number; signal?: AbortSignal }): AsyncIterable<ActorEvent>;
    blob(actor: string, digest: string, opts?: RequestOptions): Promise<{ bytes: Uint8Array; mediaType: string }>;
    tasks(actor: string, query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    task(actor: string, taskId: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    stopTask(actor: string, taskId: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    store(actor: string, query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    subagents(actor: string, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    compactions(actor: string, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
    usage(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    interrupt(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    abort(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    retry(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    compact(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    archive(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    unarchive(actor: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    secrets: {
      list(actor: string, opts?: RequestOptions): Promise<{ items: { name: string; updatedAt: number }[] }>;
      set(actor: string, name: string, value: string, opts?: RequestOptions): Promise<void>;
      delete(actor: string, name: string, opts?: RequestOptions): Promise<void>;
    };
    mcps: {
      list(actor: string, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[] }>;
      set(actor: string, name: string, body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
      delete(actor: string, name: string, opts?: RequestOptions): Promise<void>;
    };
    env: {
      set(actor: string, name: string, value: string, opts?: RequestOptions): Promise<void>;
      delete(actor: string, name: string, opts?: RequestOptions): Promise<void>;
    };
  };
  agent<A extends Agent<any, any, any, any, any>>(name: string): TypedAgentHandle<A>;

  usage: {
    get(query?: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
    calls(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
  };
  stats: {
    get(opts?: RequestOptions): Promise<Record<string, unknown>>;
  };
  keys: {
    create(body: Record<string, unknown>, opts?: RequestOptions): Promise<{ key: Record<string, unknown>; token: string }>;
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
    get(id: string, opts?: RequestOptions): Promise<Record<string, unknown>>;
    revoke(id: string, opts?: RequestOptions): Promise<void>;
  };
  settings: {
    search: {
      get(opts?: RequestOptions): Promise<Record<string, unknown>>;
      set(body: { provider: 'exa' | 'tavily' | 'brave'; apiKey: string }, opts?: RequestOptions): Promise<Record<string, unknown>>;
      delete(opts?: RequestOptions): Promise<void>;
    };
  };
  backups: {
    list(opts?: RequestOptions): Promise<Record<string, unknown>>;
    create(opts?: RequestOptions): Promise<Record<string, unknown>>;
    settings(opts?: RequestOptions): Promise<Record<string, unknown>>;
    configure(body: Record<string, unknown>, opts?: RequestOptions): Promise<Record<string, unknown>>;
  };
  audit: {
    list(query?: Record<string, unknown>, opts?: RequestOptions): Promise<{ items: Record<string, unknown>[]; nextCursor: string | null }>;
  };
  updates: {
    get(query?: { refresh?: boolean }, opts?: RequestOptions): Promise<Record<string, unknown>>;
    request(body: { version: string; scheduledAt?: number }, opts?: RequestOptions): Promise<Record<string, unknown>>;
    cancel(opts?: RequestOptions): Promise<Record<string, unknown>>;
  };
}

export function createClient(options: ClientOptions): AcentricClient;
