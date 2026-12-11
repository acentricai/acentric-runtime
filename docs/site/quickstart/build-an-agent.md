---
title: 3. Build & Deploy an Agent
description: Write a TypeScript agent with @acentric/agent, bundle it into a single ES module, and deploy a versioned release to your server.
---

# 3. Build & Deploy an Agent

In Acentric, an **agent** is plain TypeScript code written with `@acentric/agent`. You define its allowed providers, instructions, typed inputs, and tools, bundle it into a single ES module, and deploy it over HTTP. Every deploy creates an immutable version (`v1`, `v2`, …) with instant rollback.

---

## 1. Create a project

Create a working folder and install `@acentric/agent`, `zod` (or any [Standard Schema](https://standardschema.dev/) library), and `esbuild`:

```sh
mkdir my-agents && cd my-agents
npm init -y
npm install @acentric/agent zod esbuild
```

> **Installing from a local checkout**
>
> If you are working directly from a clone of the `acentric-runtime` repository, install the SDK from the repo's `sdk/agent` folder:
>
> ```sh
> npm install ../acentric-runtime/sdk/agent zod esbuild
> ```

---

## 2. Write your agent

Create `agents/assistant.ts`:

```ts
import { Agent, tool } from '@acentric/agent';
import { z } from 'zod';

export default new Agent({
  // Providers this agent is allowed to run on.
  // Keep whichever provider(s) you connected in Step 2.
  providers: [
    { id: 'anthropic' },
    { id: 'openai' },
    { id: 'fireworks' },
  ],

  // Optional per-actor configuration, validated when an actor is created.
  configuration: z.object({
    role: z.string().default('helpful engineering assistant'),
  }),

  // Instructions can be a string or a function of the actor's context.
  instructions: ({ configuration }) =>
    `You are a ${configuration.role}. Be concise, accurate, and use tools when helpful.`,

  // Typed inputs: an agent only accepts inputs it explicitly declares.
  inputs: {
    message: {
      schema: z.object({ text: z.string().min(1) }),
      handler: ({ text }) => text,
    },
  },

  // Custom tools the model can call during a turn.
  tools: {
    current_time: tool({
      description: 'Return the current UTC timestamp in ISO-8601 format.',
      schema: z.object({}),
      retrySafe: true,
      execute: () => new Date().toISOString(),
    }),

    fetch_status: tool({
      description: 'Check the HTTP status code of a public URL.',
      schema: z.object({
        url: z.string().url().describe('The public HTTP or HTTPS URL to check'),
      }),
      retrySafe: true,
      execute: async ({ url }, ctx) => {
        const res = await fetch(url, { method: 'HEAD', signal: ctx.signal });
        return JSON.stringify({ url, status: res.status, ok: res.ok });
      },
    }),
  },
});
```

A few details to notice:

- **Explicit inputs:** Actors only accept input types declared in `inputs` (even `message` must be declared). You can declare as many domain-specific input types as you want — e.g. `webhook`, `approval`, `email`, or `alert` — each with its own schema and handler.
- **Per-actor configuration:** `configuration` lets one agent power many specialized actors (for example, one actor per repository, customer, or project).
- **Crash-safe tools (`retrySafe`):** Read-only tools can set `retrySafe: true` so the engine safely re-runs them if a server restarts mid-call. Leave it `false` (the default) for tools with side effects like charging a card or sending an email.
- **Portable across providers:** Listing multiple entries in `providers` lets you run different actors on different providers — or switch an actor's provider mid-conversation later. If you are using a ChatGPT or Claude plan, add `{ id: 'chatgpt' }` or `{ id: 'claude' }` to `providers`.

---

## 3. Bundle the agent

Bundle `agents/assistant.ts` into a single, self-contained ES module:

```sh
npx esbuild agents/assistant.ts \
  --bundle \
  --format=esm \
  --platform=neutral \
  --outfile=dist/assistant.js
```

Your agent runs inside an isolated `workerd` V8 sandbox on the server, so bundling with `--format=esm --platform=neutral` ensures everything it imports is packed cleanly with standard Web APIs (`fetch`, `URL`, `crypto`, `AbortSignal`, etc.).

---

## 4. Deploy to your server

Upload the bundle under an agent name (`assistant`) using `POST /v1/deployments`:

```sh
jq -n --rawfile code dist/assistant.js \
  '{agent: "assistant", manifest: {protocol: 1}, code: $code}' |
  curl -sS "$URL/v1/deployments" \
    -H "Authorization: Bearer $KEY" \
    -H 'content-type: application/json' \
    -d @- | jq .
```

The server validates your bundle inside `workerd`, stores it immutably, and returns:

```json
{
  "agent": {
    "id": "agt_...",
    "name": "assistant",
    "activeVersion": 1,
    "..."
  },
  "deployment": {
    "id": "dep_...",
    "version": 1,
    "..."
  },
  "created": true,
  "unsetSecrets": []
}
```

### Versioning and rollback

- **Idempotent deploys:** Deploying identical code again returns `200 OK` with `"created": false` and does not bump the version.
- **Upgrades:** Deploying changed code creates `version: 2` and makes it the active version. Existing actors that are not pinned automatically move to `v2` at the start of their next turn.
- **Instant rollback:** Switch back to an earlier version at any time with:

```sh
curl -sS -X PATCH "$URL/v1/agents/assistant" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"activeVersion": 1}' | jq .
```

- **Secrets check:** If your agent declares `secrets: ['MY_API_KEY'] as const`, `unsetSecrets` warns you immediately about any secret not yet configured via `PUT /v1/agents/assistant/secrets/MY_API_KEY`.

---

## Next step

Your `assistant` agent is deployed and active at `v1`. Next, create an actor, send it inputs, and stream its live execution:

→ [4. Create & Call an Actor](./call-an-actor.md)
