---
title: Tools, Code Mode, MCP & Web Search
description: How actors take action through built-in engine tools, custom agent tools, Code Mode (QuickJS scripts or the machine tools CLI), remote Streamable HTTP MCP servers, and web search.
---

# Tools, Code Mode, MCP & Web Search

Models act on the world through **tools**. Acentric combines a small set of built-in engine tools with your agent's own custom tools, programmatic **Code Mode**, per-actor **MCP servers**, and **web search**.

---

## Built-in engine tools

Acentric only exposes built-in tools that match an actor's capabilities — keeping tool schemas lean and prompt caches stable:

| Built-in tool | Offered when | What it does |
| --- | --- | --- |
| `bash` | `agent.machine === true` | Runs shell commands on the actor's machine (with `$ACTOR_DIR`, `show`, and `tools`). |
| `code` | `agent.machine === false` AND (at least one `codemode: true` tool OR `agent.mcp === true`) | Runs isolated, replayable JavaScript in QuickJS on the engine. |
| `schedule` | Always | Schedules a future one-shot or cron wake-up (a note, a `code` script, or a `bash` check). |
| `stop` | Always | Cancels a running background task (`b1`, `s1`), a schedule (`t1`), or a spawned subagent. |
| `spawn_agent` | `agent.subagents` is non-empty | Spawns a declared child actor. |
| `message_agent` | Actor has `subagents` OR is itself a spawned child | Sends asynchronous messages between parent and child actors. |
| `web_search` | `agent.webSearch === true` AND the actor's provider has no native search | Runs web search through the server's configured fallback search provider (Exa or Tavily). |

These seven names are reserved and cannot be used as custom tool names.

---

## Custom agent tools

Define tools in your agent with `tool()` from `@acentric/agent`:

```ts
import { tool } from '@acentric/agent';
import { z } from 'zod';

export const lookupOrder = tool({
  description: 'Fetch an order by ID and return its current fulfillment status.',
  schema: z.object({
    orderId: z.string().describe('The order identifier, e.g. ORD-1042'),
  }),
  retrySafe: true,
  execute: async ({ orderId }, ctx) => {
    const key = await ctx.secrets.get('SHOP_API_KEY');
    const res = await fetch(`https://shop.example.com/api/orders/${orderId}`, {
      headers: { Authorization: `Bearer ${key}` },
      signal: ctx.signal,
    });
    return res.ok ? await res.text() : `Order ${orderId} not found (${res.status}).`;
  },
});
```

| Field | Behavior |
| --- | --- |
| `description` | Shown to the model (or returned by `describeTool` / `tools describe`). Be clear and concrete. |
| `schema` | A Standard Schema describing an object of arguments (must emit JSON Schema, as Zod does). Validated before `execute` runs. |
| `execute(args, ctx)` | Runs inside a `workerd` V8 isolate. Returns a string or `ContentPart[]` (text, images, files, audio, video). Throwing an error returns that error as the tool result so the model can recover. |
| `retrySafe` | Default `false`. Set `true` only for reads and idempotent writes so Acentric can safely re-run the tool if the server restarts mid-call. |
| `codemode` | Default `false`. Set `true` to hide the tool from the model's top-level tool schema and expose it programmatically via `code` or the `tools` CLI instead. |

---

## Direct tools vs. Code Mode

When an agent has dozens of tools (or attaches large MCP servers), passing every schema directly into the model prompt bloats context and forces one LLM round-trip per call.

Marking tools `codemode: true` — and attaching MCP servers — shifts those tools into **Code Mode**, where the model discovers tools on demand, batches calls in parallel, and filters large outputs before returning only what it needs.

How Code Mode is exposed depends on whether the actor has a machine:

### 1. Headless actors (`machine: false`): the `code` tool (QuickJS)

Without a machine, the model calls the built-in `code` tool (`{ code, wait?, timeout? }`, default timeout `60s`). Each script runs in an isolated, **deterministic QuickJS VM** on the engine (64 MiB memory cap; no filesystem, network, or imports — only ECMAScript and the sandbox globals):

```js
// Discover tools on demand
const matches = await searchTools('order');
const orders = await Promise.all(
  ['ORD-101', 'ORD-102', 'ORD-103'].map((orderId) => tools.lookup_order({ orderId })),
);
const late = orders.filter((o) => o.includes('delayed'));
await store.set('last_late_orders', late);
return late;
```

Globals available inside `code`:

- **`tools.<name>(args)`** — Calls any agent tool or attached MCP tool (`tools.mcp__<server>__<tool>`). Up to **16 concurrent calls** at once, up to **10,000 calls** per script.
- **Discovery** — `await searchTools(query, { limit?, server? })`, `await describeTool(name)`, `ALL_TOOLS`, and `await listServers()` (when `mcp: true`).
- **Output helpers** — `return value`, `text(value)`, `image(base64DataUrlOrBlock)`, `console.log(...)`, `exit()`.
- **Durable KV `store`** — `await store.get(key)`, `set(key, value)`, `delete(key)`, `list()` (up to 10 MiB per actor, also readable via `GET /v1/actors/{actor}/store`).
- **Utilities** — `await sleep(seconds)`, `await resultOf("s3")`, `await logsOf("s3")` (inspecting output from earlier script tasks).

Because the QuickJS VM is deterministic (`Date` advances only on recorded results, `Math.random` is seeded per script, UTC clock), **running `code` scripts replay safely across server restarts** without re-executing finished tool calls.

### 2. Machine-enabled actors (`machine: true`): the `tools` CLI inside `bash`

Actors with a machine have `bash` and **no separate `code` tool**. Instead, the machine daemon places the `tools` CLI on `PATH`, giving the model one unified scripting environment (shell, Python, `jq`, files) for both local work and engine-backed tools:

```sh
# Discover servers and tools
tools servers
tools search "invoice"
tools describe mcp__stripe__list_invoices

# Call a tool with inline JSON, heredoc stdin, or --in / --out files
tools call lookup_order '{"orderId":"ORD-1042"}'

tools call create_report --out report.json <<'EOF'
{
  "title": "Weekly Summary",
  "notes": "Contains 'quotes' and multiline text safely"
}
EOF

# Execute multiple tool calls concurrently (default concurrency 8, max 16)
tools batch --concurrency 8 <<'EOF'
{"name": "lookup_order", "args": {"orderId": "ORD-101"}}
{"name": "lookup_order", "args": {"orderId": "ORD-102"}}
{"name": "lookup_order", "args": {"orderId": "ORD-103"}}
EOF
```

Every `tools` call is proxied over the daemon's WebSocket and executed **on the engine** (in `workerd` for agent tools, or via the engine's MCP client for MCP servers). **Agent secrets and MCP headers never leave the engine and never enter the machine's environment.**

---

## Remote HTTP MCP servers

Set `mcp: true` on an agent to allow attaching remote [Model Context Protocol (MCP)](https://modelcontextprotocol.io) servers (Streamable HTTP) to individual actors — either at actor creation (`mcps`) or dynamically at any time, even while an actor is `working`:

```sh
curl -sS -X PUT "$URL/v1/actors/$ACTOR/mcps/deepwiki" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "url": "https://mcp.deepwiki.com/mcp",
    "description": "Search and read open-source repository documentation.",
    "headers": {
      "Authorization": "Bearer ..."
    }
  }'
```

How MCP works in Acentric:

- **Sealed headers:** Static headers (such as Bearer tokens or API keys) are encrypted at rest with `ACENTRIC_SECRET_KEY`, never returned by `GET`, and sent strictly from the engine.
- **Lazy discovery:** Attaching an MCP server never dumps hundreds of schemas into the system prompt. The model sees server names/descriptions via `listServers()` / `tools servers`, searches tools with `searchTools` / `tools search`, and invokes them as `tools.mcp__<server>__<tool>` (or `tools call mcp__<server>__<tool>`).
- **Quiet updates:** Adding, updating, or removing an MCP server appends a `quiet` `<notice>` to the actor's log without waking an `idle` actor.
- **SSRF protection:** By default (`ACENTRIC_AGENT_NETWORK=public`), the engine resolves MCP hostnames at dial time and blocks loopback, link-local (`169.254.0.0/16`), and private RFC-1918 / ULA addresses.

---

## Web Search

Set `webSearch: true` on an agent to give its actors live web search:

- **Providers with native web search** (`anthropic`, `openai`, `chatgpt`, `claude`): Acentric enables the provider's built-in web search directly in the model call.
- **Providers without native web search** (`fireworks`): Acentric automatically offers the built-in `web_search` tool backed by the server's configured **fallback search provider** — **Exa** or **Tavily** — configured via `PUT /v1/settings/search` (or environment variables).

If you try to create or move a `webSearch: true` actor onto a provider with no native search while no fallback search is configured on the server, Acentric fails fast with `503 unavailable` rather than silently disabling search.

---

## Next

- [Machines & Sandboxes](./machines-and-sandboxes.md)
- [Subagents](./subagents.md)
