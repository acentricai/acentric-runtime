---
title: Agents & Deployments
description: How to author agents in TypeScript with @acentric/agent and ship immutable, versioned deployments with instant rollbacks.
---

# Agents & Deployments

An **agent** is the code you write and deploy. It defines how its actors behave: which providers they may run on, their instructions, their configuration schema, what typed inputs they accept, which tools and secrets they use, and whether they work on machines, MCP servers, or subagents.

A **deployment** is an immutable numbered snapshot (`v1`, `v2`, …) of an agent's bundled code.

---

## Authoring an agent with `@acentric/agent`

An agent is a TypeScript (or JavaScript) ES module whose default export is `new Agent({ ... })`. `@acentric/agent` is zero-dependency and works with any [Standard Schema v1](https://standardschema.dev) validation library (`zod`, `valibot`, `arktype`, etc.).

```ts
import { Agent, tool } from '@acentric/agent';
import { z } from 'zod';

export default new Agent({
  providers: [
    { id: 'anthropic', compaction: { 'claude-opus-5-5': { thresholdTokens: 150_000 } } },
    { id: 'openai' },
  ],
  configuration: z.object({
    shop: z.string(),
    tone: z.enum(['formal', 'friendly']).default('friendly'),
  }),
  secrets: ['SHOP_API_KEY'] as const,
  instructions: ({ configuration }) =>
    `You handle support for ${configuration.shop} in a ${configuration.tone} tone.`,
  inputs: {
    message: {
      schema: z.object({ text: z.string().min(1) }),
      handler: ({ text }) => text,
    },
    ticket: {
      schema: z.object({
        id: z.string(),
        from: z.string(),
        subject: z.string(),
        body: z.string(),
      }),
      handler: (t) => `Ticket #${t.id} from ${t.from}: ${t.subject}\n\n${t.body}`,
    },
  },
  tools: {
    lookup_order: tool({
      description: 'Fetch order status and shipment details by order ID.',
      schema: z.object({ orderId: z.string() }),
      retrySafe: true,
      execute: async ({ orderId }, ctx) => {
        const apiKey = await ctx.secrets.get('SHOP_API_KEY');
        const res = await fetch(`https://api.example.com/orders/${orderId}`, {
          headers: { Authorization: `Bearer ${apiKey}` },
          signal: ctx.signal,
        });
        return await res.text();
      },
    }),
  },
});
```

### Agent options

Only `providers` and `instructions` are required. Structural mistakes (missing descriptions, non-object tool schemas, duplicate providers, or reserved names) fail immediately with `InvalidAgent` when the bundle is inspected at deploy time.

| Option | Required | Purpose |
| --- | --- | --- |
| `providers` | Yes | Non-empty list of allowed providers (`anthropic`, `openai`, `fireworks`, `chatgpt`, `claude`), with optional per-model `compaction` thresholds. |
| `instructions` | Yes | Static string or pure synchronous function `(ctx) => string` generating the system prompt per actor. |
| `configuration` | No | Standard Schema validating the JSON object passed when creating or updating an actor. Without it, actors accept no configuration. |
| `inputs` | No | Map of declared input types (`schema` + `handler`). An actor accepts **only** declared types — even `message` must be declared. Reserved names: `notice`, `agent`. |
| `tools` | No | Custom tools defined with `tool({ description, schema, retrySafe?, codemode?, execute })`. Reserved names: `bash`, `code`, `stop`, `spawn_agent`, `message_agent`, `schedule`, `web_search`. |
| `secrets` | No | Closed allowlist of secret names (`^[A-Za-z_][A-Za-z0-9_]{0,127}$`) that the agent's code may read via `ctx.secrets.get(name)`. |
| `machine` | No | `true` if every actor runs on a machine (enables `bash` and `ctx.machine`). Default `false`. |
| `mcp` | No | `true` to allow attaching Streamable HTTP MCP servers to actors. Default `false`. |
| `webSearch` | No | `true` to enable web search (provider-native, or server fallback search when the provider has none). Default `false`. |
| `subagents` | No | Map of child agents this actor may spawn via `spawn_agent`, each with `description`, optional `schema`, and `create(args, ctx)`. |

### Instructions and the engine scaffold

When `instructions` is a function, it receives a pure `InstructionsContext` (`agent`, `actor`, `model`, `configuration`, and metadata-only `machine: { id, cwd } | null`) — no `secrets`, no `signal`, and no file I/O. It runs synchronously when an actor is created, when its name/model/configuration changes, or when it upgrades to a new deployment. Keep it deterministic (no timestamps or randomness) so prompt caches stay hot.

Acentric automatically prepends a minimal, cache-stable **engine scaffold** before your instructions explaining only the built-in capabilities active for that actor (`bash` or `code`, tasks, notices, subagents). You only need to describe the agent's job.

### Runtime context (`Context`)

Every `tool.execute`, `input.handle`, and `subagent.create` receives a `Context` object:

| Field | Description |
| --- | --- |
| `agent` | `{ id, name }` |
| `actor` | `{ id, name, externalId }` (`name` and `externalId` are `null` if unset) |
| `model` | `{ provider, id, reasoning }` |
| `configuration` | Validated configuration object (or `undefined` if no schema is declared) |
| `machine` | `{ id, cwd, read(path), readText(path), write(path, data) }` when `machine: true`, else `null` |
| `secrets` | `{ get(name) }` — throws `SecretNotSet` if unset; rejects any name not listed in `secrets` |
| `signal` | `AbortSignal` aborted when a turn or call is interrupted or cancelled |

### Type extractors

`@acentric/agent` exports type helpers so your calling application stays strictly typed against your agent definition:

- `ConfigurationOf<typeof myAgent>` — validated configuration output type
- `InputsOf<typeof myAgent>` — map of input names to payload input types
- `CreateActorOf<typeof myAgent>` — exact `POST /v1/agents/{agent}/actors` payload shape

---

## Isolation: how agent bundles execute

Agent code does **not** run in Node.js inside the engine process. You bundle your TypeScript and all of its dependencies into a single Web-standard ES module:

```sh
npx esbuild agents/support.ts \
  --bundle \
  --format=esm \
  --platform=neutral \
  --outfile=dist/support.js
```

On the server, bundles execute inside isolated **`workerd`** V8 worker processes (controlled by `ACENTRIC_CODE_PROCESSES`, default `2`). You have standard Web APIs (`fetch`, `URL`, `crypto`, `TextEncoder`, `AbortSignal`) and pure-JS npm packages, with strict process isolation from the Go engine and SSRF network egress protection (`ACENTRIC_AGENT_NETWORK=public` by default).

---

## Immutable deployments & versioning

Deploying via `POST /v1/deployments` sends `{ agent, manifest: { protocol: 1 }, code, activate? }`:

1. **Inspection:** The server loads the bundle in `workerd`, validates its `Agent` definition, and rejects invalid agents (`400 invalid_agent`) or unsupported protocols (`400 unsupported_protocol`).
2. **Content deduplication:** If the SHA-256 hash matches the agent's latest deployment, no new version is created (`200 OK`, `"created": false`).
3. **Immutable versioning:** Changed code creates `vN+1` (`201 Created`, `"created": true`). A deployment's code never mutates after creation and can always be retrieved via `GET /v1/agents/{agent}/deployments/{deployment}/code`.
4. **Secret readiness:** The response includes `unsetSecrets` — any secret declared in `secrets` that is not yet configured on the agent.

Agent names follow `^[a-z0-9][a-z0-9_-]{0,62}$` (and cannot collide with ID prefixes like `agt_`, `dep_`, `act_`). Every agent endpoint accepts either the agent's `agt_...` ID or its name.

---

## Active version, upgrades & rollbacks

Every agent has one **active** deployment. By default, each new deploy becomes active unless you pass `"activate": false` (useful for canarying a new version on specific actors first).

### Following vs. pinning

- **Following (default):** Actors created without an explicit `version` follow the agent's active deployment. When a new version becomes active, in-flight turns finish on the version they started on; idle actors upgrade automatically at the start of their next turn.
- **Pinned:** Creating an actor with `"version": 3` (or patching `"version": 4`) pins it to that deployment. Patch `"version": "active"` to resume following.

### Safe schema upgrades (`behind`)

When a following actor upgrades before its next turn, Acentric re-validates its stored `configuration` against the new deployment's schema and regenerates its `instructions`.

If the stored configuration no longer fits the new schema (for example, you added a required field without a default), the actor does **not** break: it stays on its previous deployment and records `behind: { deployment, reason }` on its metadata. Either update the actor's configuration or deploy a schema with a default, and it will catch up on its next turn.

### Instant rollbacks

To roll back an agent to a previous deployment:

```sh
curl -sS -X PATCH "$URL/v1/agents/support" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"activeVersion": 1}'
```

Every following actor moves back to `v1` on its next turn.

---

## Next

- [Actors, Conversations & State](./actors.md)
- [Inputs, Turns, Durability & Compaction](./turns-and-durability.md)
