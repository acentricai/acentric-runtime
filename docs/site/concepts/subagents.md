---
title: Subagents
description: Delegate work to isolated child actors with spawn_agent and message_agent, inherit accounts and machines, cascade aborts, and roll up usage across the tree.
---

# Subagents

An actor can **spawn** other actors, brief them asynchronously, and receive their reports back in its mailbox.

Each subagent is a first-class actor with its own conversation history, model (even on a different provider), tools, and lifecycle. Unlike one-shot function calls, a subagent stays alive after reporting back — its parent can follow up with new instructions without re-briefing it from scratch.

---

## Declaring subagents

A subagent is any other agent deployed on your server. Declare which agents an actor is allowed to spawn in `subagents`:

```ts
import { Agent } from '@acentric/agent';
import { z } from 'zod';

export default new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'You coordinate work and delegate research to specialized subagents.',
  inputs: {
    message: {
      schema: z.object({ text: z.string() }),
      handler: ({ text }) => text,
    },
  },
  subagents: {
    quick_researcher: {
      agent: 'researcher', // deployed agent name (defaults to the alias key if omitted)
      description: 'Fast web and document lookup for straightforward questions.',
      create: () => ({
        model: { provider: 'fireworks', id: 'accounts/fireworks/models/deepseek-v4p1-flash-1017' },
      }),
    },
    deep_researcher: {
      agent: 'researcher',
      description: 'Thorough multi-step analysis for complex technical or legal questions.',
      schema: z.object({
        topic: z.enum(['technical', 'legal']),
      }),
      create: ({ topic }, ctx) => ({
        model: { provider: 'openai', id: 'gpt-6.2-sol', reasoning: 'high' },
        configuration: { topic, requestedBy: ctx.actor.name },
        inheritMcps: true,
      }),
    },
  },
});
```

You can list the same deployed agent under multiple aliases (such as `quick_researcher` and `deep_researcher`) with different models, reasoning levels, or configurations.

### What `create(args, ctx)` controls

Every subagent must define a `create` callback returning a `SpawnedActor`:

| Field | Behavior |
| --- | --- |
| `model` | **Required** (`{ provider, id, reasoning? }`). `reasoning` defaults to `medium`. Validated against the child agent's declared providers and catalog. |
| `configuration` | Optional JSON object validated by the child agent's `configuration` schema. |
| `machine` | Optional. If omitted and the child agent has `machine: true`, the child automatically inherits its parent's machine, `cwd`, and `machine.env`. Pass a different `{ id, cwd, env? }` to override, or `null` for none. |
| `secrets` | Optional per-actor secret overrides for the child (otherwise the child uses its own agent-level secrets). |
| `mcps` | Optional custom MCP servers for the child. |
| `inheritMcps` | Pass `true` (or an array of MCP server names) to copy the parent's attached MCP servers onto the child **without ever exposing sealed headers** to agent code. |

Every child automatically inherits its parent's **model accounts** map (`accounts`), so every level of a multi-provider subagent tree bills and authenticates cleanly under the same accounts.

---

## How parent and child communicate

When an agent declares `subagents`, its model automatically receives two built-in tools:

- **`spawn_agent({ agent, name, params? })`** — Creates a new idle child actor under a parent-scoped `name` (`1–64` alphanumeric/`_`/`-` characters, cannot be `parent` or duplicate an existing child name).
- **`message_agent({ to, message })`** — Sends an asynchronous message to a named child.

If the model calls `spawn_agent` and `message_agent` in the same step, Acentric guarantees `spawn_agent` runs first so `message_agent` can immediately brief the newly created child.

### Message flow & privacy

- **Parent → Child:** Arrives in the child's mailbox as `<message from="parent">...</message>`, waking the child if it is `idle`.
- **Child → Parent:** A spawned child automatically gets `message_agent` and calls `message_agent({ to: "parent", message: "..." })`. The report lands in the parent's mailbox as `<notice from="<childName>">...</notice>`, waking the parent.
- **Strictly hierarchical:** Conversations are private by default — only explicit `message_agent` calls cross boundaries. Sibling-to-sibling messaging is rejected; coordination always flows up and down the tree.
- **Crash-safe spawning:** Both `spawn_agent` and `message_agent` are idempotent by tool-call ID across server restarts, so a restart mid-step never spawns duplicate children or double-delivers a briefing.

---

## Stopping, aborting & inspecting trees

- **Stopping a child:** The parent model can call `stop({ id: "<childName>" })` to stop a child (and recursively stop anything that child spawned).
- **Cascading abort:** Calling `POST /v1/actors/{actor}/abort` on a parent stops its active turn, all running tasks, and recursively aborts its direct subagents (persisted durably so even a crash mid-abort finishes cleanly on restart).
- **Listing subagents:** Inspect direct children via `GET /v1/actors/{actor}/subagents` or `GET /v1/actors?parent=<actorId>`. Each child is a regular actor whose messages, tasks, and SSE stream can be inspected independently.
- **Usage & cost rollups:** Query aggregate token usage and cost across an entire subagent tree — broken down by provider, model, or actor — with `GET /v1/usage?root=<rootActorId>&by=provider`.

---

## Next

- [Schedules & Background Tasks](./schedules-and-tasks.md)
- [Providers, Models & Usage](./providers-and-models.md)
