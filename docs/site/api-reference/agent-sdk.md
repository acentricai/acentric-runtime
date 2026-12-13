---
title: Agent SDK Reference (@acentric/agent)
description: TypeScript API reference for @acentric/agent — Agent, tool(), Context, InstructionsContext, ContentPart, SpawnedActor, errors, and type extractors.
---

# Agent SDK Reference (`@acentric/agent`)

Zero-dependency ES module SDK for authoring deployable Acentric agents. Compatible with any [Standard Schema v1](https://standardschema.dev) validation library (Zod, Valibot, ArkType, etc.).

## Exports

### `new Agent(options)`

Creates a deployable agent bundle (default export of your agent entrypoint).

```ts
export default new Agent<P, M, TSecrets, TConfigSchema, TInputs>(options);
```

**`AgentOptions`**

| Property | Type | Required | Description |
| --- | --- | --- | --- |
| `providers` | `readonly [ProviderEntry<P>, ...ProviderEntry<P>[]]` | Yes | Non-empty list of allowed providers: `{ id: string, compaction?: Record<string, ModelCompaction> }`. |
| `instructions` | `string \| ((ctx: InstructionsContext<TConfig, M>) => string)` | Yes | Static prompt string or pure synchronous function. |
| `configuration` | `StandardSchema<JsonObject>` | No | Schema validating per-actor `configuration` (must output a plain JSON object). |
| `inputs` | `Record<string, Input>` | No | Declared external input types (`{ schema, handler }`). Reserved names: `notice`, `agent`. |
| `tools` | `Record<string, Tool>` | No | Custom tools created with `tool()`. Reserved names: `bash`, `code`, `stop`, `spawn_agent`, `message_agent`, `schedule`, `web_search`. |
| `secrets` | `readonly string[]` | No | Closed allowlist of secret names (`^[A-Za-z_][A-Za-z0-9_]{0,127}$`). |
| `machine` | `boolean` | No | `true` to require a machine on every actor (`bash` + `ctx.machine`). Default `false`. |
| `mcp` | `boolean` | No | `true` to allow per-actor remote HTTP MCP servers. Default `false`. |
| `webSearch` | `boolean` | No | `true` to enable native or fallback web search. Default `false`. |
| `subagents` | `Record<string, Subagent>` | No | Declared child agents spawnable via `spawn_agent`. |

**`ModelCompaction`**

```ts
interface ModelCompaction {
  readonly thresholdTokens?: number;
  readonly retainRecentTokens?: number;
}
```

---

### `tool(definition)`

Helper preserving strict TypeScript argument inference from `schema`.

```ts
interface Tool<S extends ToolSchema, TConfig, TMachine, TSecrets> {
  readonly description: string;
  readonly schema: S; // StandardSchema outputting JsonObject, with jsonSchema support
  readonly retrySafe?: boolean; // default false
  readonly codemode?: boolean; // default false
  readonly execute: (
    args: OutputOf<S>,
    context: Context<TConfig, TMachine, TSecrets>,
  ) => Content | Promise<Content>;
}
```

---

### `Input`

```ts
interface Input<S extends StandardSchema, TConfig, TMachine, TSecrets> {
  readonly schema: S;
  readonly handler: (
    payload: OutputOf<S>,
    context: Context<TConfig, TMachine, TSecrets>,
  ) => Content | Promise<Content>;
}
```

---

### `Subagent` & `SpawnedActor`

```ts
interface Subagent<S, TConfig, TMachine, TSecrets> {
  readonly agent?: string; // deployed agent name; defaults to map key alias
  readonly description: string;
  readonly schema?: S; // optional StandardSchema for spawn_agent `params`
  readonly create: (
    args: S extends StandardSchema ? OutputOf<S> : undefined,
    context: Context<TConfig, TMachine, TSecrets>,
  ) => SpawnedActor | Promise<SpawnedActor>;
}

type PersistentModel = {
  readonly provider: 'openai';
  readonly id: 'gpt-6.3-astra';
  readonly reasoningMode: 'persistent';
  readonly reasoning?: never;
};

interface SpawnedActor {
  readonly model: PersistentModel | {
    readonly provider: string;
    readonly id: string;
    readonly reasoning?: Reasoning; // default 'medium'
    readonly reasoningMode?: never;
  };
  readonly configuration?: JsonObject;
  readonly machine?: ActorMachine | null; // omit to inherit parent's machine; null for none
  readonly secrets?: Record<string, string>;
  readonly mcps?: Record<string, ActorMcpConfig>;
  readonly inheritMcps?: boolean | readonly string[];
}
```

---

### `Context` & `InstructionsContext`

Passed to `tool.execute`, `input.handle`, and `subagent.create`:

```ts
interface Context<TConfig, TMachine extends Machine | null, TSecrets extends string> {
  readonly agent: { readonly id: string; readonly name: string };
  readonly actor: { readonly id: string; readonly name: string | null; readonly externalId: string | null };
  readonly model: PersistentModel | { readonly provider: string; readonly id: string; readonly reasoning: Reasoning; readonly reasoningMode?: never };
  readonly configuration: TConfig;
  readonly machine: TMachine;
  readonly secrets: { get(name: TSecrets): Promise<string> };
  readonly signal: AbortSignal;
}
```

Passed to synchronous `instructions(ctx)` (no `secrets`, `signal`, or file I/O):

```ts
interface InstructionsContext<TConfig, M extends boolean> {
  readonly agent: { readonly id: string; readonly name: string };
  readonly actor: { readonly id: string; readonly name: string | null; readonly externalId: string | null };
  readonly model: PersistentModel | { readonly provider: string; readonly id: string; readonly reasoning: Reasoning; readonly reasoningMode?: never };
  readonly configuration: TConfig;
  readonly machine: M extends true ? { readonly id: string; readonly cwd: string } : null;
}
```

**`Machine` (when `machine: true`)**

```ts
interface Machine {
  readonly id: string;
  readonly cwd: string;
  read(path: string): Promise<Uint8Array>;
  readText(path: string): Promise<string>;
  write(path: string, data: string | Uint8Array): Promise<void>;
}
```

---

### `Content`, `ContentPart`, `MediaSource`, `AudioSource` & `VideoSource`

```ts
type Reasoning = 'low' | 'medium' | 'high' | 'xhigh' | 'max';

type MediaSource =
  | { readonly type: 'url'; readonly url: string }
  | { readonly type: 'base64'; readonly mediaType: string; readonly data: string }
  | { readonly type: 'blob'; readonly digest: string; readonly mediaType: string; readonly size: number }
  | { readonly type: 'file_id'; readonly id: string };

type RecordingSource =
  (
    | { readonly type: 'base64'; readonly data: string }
    | { readonly type: 'blob'; readonly digest: string; readonly size: number }
  );

type VideoSource = RecordingSource & {
  readonly mediaType: 'video/mp4' | 'video/webm';
  readonly sampleRate?: never;
};

type AudioSource = RecordingSource &
  (
    | { readonly mediaType: 'audio/wav' | 'audio/mpeg' | 'audio/mp4' | 'audio/webm' | 'audio/ogg'; readonly sampleRate?: never }
    | { readonly mediaType: 'audio/pcm'; readonly sampleRate: number }
  );

type ContentPart =
  | { readonly type: 'video'; readonly source: VideoSource; readonly filename?: string }
  | { readonly type: 'audio'; readonly source: AudioSource; readonly filename?: string }
  | { readonly type: 'text'; readonly text: string }
  | { readonly type: 'image'; readonly source: MediaSource }
  | { readonly type: 'file'; readonly source: MediaSource; readonly filename?: string };

type Content = string | readonly ContentPart[];
```

Use plain base64 without a data URL prefix, or reference a blob already linked to the actor.
Raw PCM requires mono signed 16-bit little-endian samples and an integer `sampleRate` from
8,000 to 48,000 Hz. Video accepts MP4 and WebM up to 50 MiB after base64 encoding.
Only `openai` with `gpt-6.3-astra` receives audio or client video references. The server
answers video reads with metadata, JPEG frames and WAV audio. Other models receive
a text placeholder.

---

### Errors & Constants

| Export | Kind | Description |
| --- | --- | --- |
| `InvalidAgent` | `class extends Error` | Thrown by `new Agent(...)` on structural definition errors. |
| `SecretNotSet` | `class extends Error` | Thrown by `ctx.secrets.get(name)` when a declared secret has no agent or actor value (`err.secretName`). |
| `BUNDLE_PROTOCOL` | `const = 1` | Current bundle protocol version (`manifest.protocol`). |
| `BUNDLE_ENTRY` | `const = 'acentric.bundle'` | `Symbol.for(BUNDLE_ENTRY)` contract key. |

---

### Type Extractors

- `ConfigurationOf<typeof myAgent>` — Validated `configuration` output type.
- `InputsOf<typeof myAgent>` — Map of declared input names to their schema input types.
- `CreateActorOf<typeof myAgent>` — Exact request body type for `POST /v1/agents/{agent}/actors`.
