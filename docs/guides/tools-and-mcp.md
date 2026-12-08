# Tools and MCP servers

The model does its work through tools. The engine gives it its own (`bash`, `code`, `schedule`,
`stop`, the subagent tools and a fallback `web_search`: see
[Concepts](../concepts.md#tools-scripts-and-mcp-servers)), and an agent adds its own with
`tool()`, and its actors MCP servers.

## A tool

```ts
import { tool } from '@acentric/agent';
import { z } from 'zod';

export const lookupOrder = tool({
  description: 'Finds an order by its ID.',
  schema: z.object({ id: z.string() }),
  retrySafe: true,
  execute: async ({ id }, context) => {
    const key = await context.secrets.get('SHOP_API_KEY');
    const response = await fetch(`https://shop.example.com/orders/${id}`, {
      headers: { authorization: `Bearer ${key}` },
      signal: context.signal,
    });
    return response.ok ? await response.text() : `No order ${id}.`;
  },
});
```

| Field         | What it is                                                                                                                   |
| ------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| `description` | What it does, for the model. This is most of what the model goes on: write it well.                                          |
| `schema`      | A Standard Schema of its arguments, an object, that can give its JSON Schema (as Zod's does): the model is sent that, and `execute` gets the arguments checked and typed. |
| `execute`     | Runs the call, with the arguments and the [context](writing-an-agent.md#the-context). Returns text, or parts such as images. |
| `retrySafe`   | `true` when the call can be made again safely. See below.                                                                    |
| `codemode`    | `true` makes it a function the model's scripts call, in place of a tool of its own.                                          |

A tool is added to an agent by name: `tools: { lookup_order: lookupOrder }`. The name is what the
model calls it, and is not one of the engine's own.

A thrown error is the call's result: the model is told it failed, and why, and carries on.

### When the engine stops in the middle of a call

The engine stores each call before it runs, and its result as soon as it ends. If it stops while
`execute` runs, the next engine decides what to do with that call:

- **`retrySafe: true`**: the call is made again. Use it for reads, and for writes that are the
  same done twice (an upsert, a request with an idempotency key).
- **Without it**: the call is not made again. The model is told it was cut off and may or may
  not have happened, and decides what to do. This is the safe default for anything that sends,
  pays or creates.

## Code mode and scripts

A tool with `codemode: true` is not offered to the model directly. Instead, an actor with no
machine gets the `code` tool, and writes JavaScript that calls the tool as a function:

```js
const orders = await Promise.all(ids.map((id) => tools.lookup_order({ id })));
return orders.filter((o) => o.includes('late'));
```

This is for tools the model calls many at a time, or whose results it wants to filter before
reading: one script makes all the calls and returns only what matters, instead of a turn of the
conversation per call. Up to 16 calls are under way at once.

A script runs in QuickJS, on the engine. It has no files, no network, no timers and no imports,
and reaches the outside only through the tools it is given. It is deterministic, so it survives
a restart of the engine: the calls it made are stored, and when it runs again from the top it is
handed their results rather than making them again. It also has `searchTools`, `describeTool`
and `ALL_TOOLS` to find what it can call, `sleep`, and a store of the actor's own (`store.get`,
`set`, `delete`, `list`).

An actor with a machine has no `code`: it calls the same tools from its commands, with the
`tools` program on the machine (`tools search`, `tools describe`, `tools call <name> '<json>'`).
The call is made by the engine, and the secrets it reads never reach the machine.

## MCP servers

An agent with `mcp: true` has actors that may be given [MCP](https://modelcontextprotocol.io)
servers over HTTP, each with its own URL, description and headers:

```sh
curl -sS -X PUT "$URL/v1/actors/$ACTOR/mcps/docs" -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"url": "https://docs-mcp.example.com/mcp", "description": "Searches the help centre.",
       "headers": {"authorization": "Bearer ..."}}'
```

or in `mcps` when the actor is created. The headers are kept sealed, and are sent by the engine
alone. The servers' tools are called from scripts, as `tools.mcp__<server>__<tool>`, as tools in
code mode are; `listServers()` lists them. The model is not sent every server's tools ahead: it
looks them up when it needs them, so write the description as what the server is for. Adding,
changing or removing one tells the actor so, quietly, without waking it.

## What agents' code can reach

Tools and handlers run in V8 isolates of `workerd` processes, apart from the engine's own
process, with only the web platform: `fetch`, timers, `crypto`. They have no file system, and
none of the engine's memory or environment. That keeps a fault in an agent from being a fault in
the engine, but it is not a wall against code meant to do harm: deploy code you trust.

By default, agents' code and the MCP servers actors are given reach public addresses only, not
the server's own machine, its private network or a cloud's metadata address. The server's
operator can open that up with `ACENTRIC_AGENT_NETWORK` and `ACENTRIC_AGENT_NETWORK_ALLOW`
([settings](../self-hosting/settings.md)).
