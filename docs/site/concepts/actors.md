---
title: Actors, Conversations & State
description: Understand actor lifecycle, idempotent creation, seq-ordered conversations, whole-message SSE streaming, multimodal blobs, and actor state.
---

# Actors, Conversations & State

An **actor** is one durable, addressable instance of an agent — one conversation, one mailbox, and one isolated set of state, secrets, and resources.

While idle, an actor holds **no running process and no open connection**. Its entire state lives in the database, so a single server can hold tens of thousands of sleeping actors and wake any one of them the instant an input or schedule arrives.

---

## Creating an actor

Create an actor with `POST /v1/agents/{agent}/actors`:

```json
{
  "name": "acme-support",
  "externalId": "customer:acme",
  "model": {
    "provider": "anthropic",
    "id": "claude-sonnet-5-5",
    "reasoning": "medium"
  },
  "accounts": {
    "anthropic": "acc_..."
  },
  "configuration": {
    "shop": "Acme",
    "tone": "friendly"
  },
  "secrets": {
    "SHOP_API_KEY": "sk_live_..."
  }
}
```

Key properties at creation time:

- **Idempotency (`externalId`):** If you supply your own `externalId` (such as a customer ID, pull request URL, or ticket ID), calling `POST /v1/agents/{agent}/actors` again with the same `externalId` returns the existing actor unchanged (`200 OK`, `"created": false`) instead of creating a duplicate.
- **Validation up front:** Creation fails fast if `model.provider` is not declared by the agent, `model.id` is not in that provider's catalog, `configuration` fails the agent's schema (`400 invalid_configuration`), `machine` is missing on a `machine: true` agent (or passed on a `machine: false` agent), `secrets` names an undeclared secret, `mcps` is passed when `mcp: false`, or `webSearch: true` requires a fallback search provider that isn't configured (`503 unavailable`).
- **Always starts `idle`:** Creating an actor does not call the model until you send an input.

---

## Lifecycle & mutability

Every actor is in one of three statuses:

| Status | Meaning |
| --- | --- |
| `idle` | Waiting for work. Holds no compute resources. Accepts inputs and all updates. |
| `working` | Currently executing a turn (calling the model or running tools). Still accepts new inputs into its mailbox and live credential/sub-resource updates. |
| `archived` | Read-only and dormant. Rejects inputs and mutations (`409 actor_archived`) until unarchived. |

### What can be changed when

Acentric enforces a strict mutability boundary so active turns stay consistent while urgent operational fixes never wait:

- **Mutable anytime (even while `working`):**
  - Model account bindings (`PATCH /v1/actors/{actor}` with `{ accounts }`)
  - Actor secrets (`PUT` / `DELETE /v1/actors/{actor}/secrets/{name}`)
  - Attached MCP servers (`PUT` / `DELETE /v1/actors/{actor}/mcps/{name}`)
  - Machine environment variables (`PUT` / `DELETE /v1/actors/{actor}/env/{name}`)
- **Mutable only while `idle`** (`409 actor_busy` if working):
  - `name`, `model` (provider, model ID, or reasoning effort), `configuration`, and `version` pinning (`PATCH /v1/actors/{actor}`)
  - Archiving (`POST /v1/actors/{actor}/archive`) and manual compaction (`POST /v1/actors/{actor}/compact`)

### Archiving and deleting

- `POST /v1/actors/{actor}/archive` transitions an `idle` actor to `archived`.
- `POST /v1/actors/{actor}/unarchive` returns it to `idle`.
- `DELETE /v1/actors/{actor}` permanently deletes an archived actor (pass `?force=true` to delete an active actor without archiving first), cascading to its subagents, inputs, messages, KV store, and secrets.

---

## Conversation log

Every event in an actor's history is appended to an immutable, monotonically numbered conversation log (`seq: 1, 2, 3, ...`), readable via `GET /v1/actors/{actor}/messages` (supporting `?after=<seq>`, `?before=<seq>`, `?order=asc|desc`, `?limit=`, and cursor pagination).

Each `ConversationEntry` has a `role`:

| Role | What it represents |
| --- | --- |
| `input` | An external typed input accepted into the mailbox and delivered to the model. |
| `notice` | An internal/system notice (completed background task, fired schedule, subagent reply, MCP change, or post-compaction summary). |
| `assistant` | A model response (text, reasoning, and/or tool calls). |
| `tool` | The result of a tool call (text and/or multimodal parts). |
| `native` | Provider-specific mid-conversation control items (such as mid-conversation reasoning level updates). |
| `compaction` | A non-destructive compaction checkpoint (raw entries before it remain readable in the log). |

---

## Whole-message SSE streaming

Subscribe to an actor in real time via Server-Sent Events:

```sh
curl -sSN "$URL/v1/actors/$ACTOR/events?after=0" \
  -H "Authorization: Bearer $KEY"
```

Acentric intentionally streams **persisted whole messages**, not ephemeral token chunks:

```text
id: 12
event: message
data: {"type":"message","entry":{"seq":12,"role":"assistant","data":{...},"createdAt":1765432100000}}

event: status
data: {"type":"status","status":"idle","pendingInputs":0,"lastTurn":{"end":"ok","at":1765432100120}}
```

- Every `message` event carries `id: <seq>` and is emitted **after** it is durably committed.
- `status` events carry no `id` and reflect transitions (`working`, `idle`, `archived`), `pendingInputs`, and `lastTurn`.
- **Exact resume without gaps or duplicates:** Reconnect with the standard HTTP `Last-Event-ID: <seq>` header (or `?after=<seq>`). The server replays every stored entry with `seq > after`, sends the current `status`, and seamlessly switches to live streaming.

---

## Multimodal content & Blobs

Inputs and tool results aren't limited to plain strings. Any `input.handler` or `tool.execute` can return either a `string` or an array of `ContentPart` objects:

```ts
return [
  { type: 'text', text: 'Here is the invoice PDF and screenshot:' },
  { type: 'image', source: { type: 'base64', mediaType: 'image/png', data: pngBase64 } },
  { type: 'file', filename: 'invoice.pdf', source: { type: 'url', url: 'https://example.com/invoice.pdf' } },
];
```

- **Content-addressed Blobs:** Binary images and files (including screenshots captured via `show <file>` on a machine) are stored as content-addressed blobs linked to the actor and served via `GET /v1/actors/{actor}/blobs/{digest}`. An actor can only access blobs linked to it (`404 not_found` for any other digest).
- **Provider capability adaptation:** When calling a model, Acentric hydrates blobs into provider-native multimodal blocks (e.g., Anthropic `image`/`document`, OpenAI `input_image`/`input_file`). If an actor later switches to a text-only model (such as Fireworks `glm-5p3`), Acentric automatically downgrades unsupported image/file parts into safe descriptive text placeholders so the conversation never breaks with a `400`.

---

## Per-actor state: KV Store vs. `$ACTOR_DIR`

Actors have persistent storage across turns and compactions, tailored to their execution mode:

- **Headless actors (`machine: false`, with Code Mode):** Have a built-in durable key-value **`store`** inside `code` scripts (`store.get`, `store.set`, `store.delete`, `store.list`, up to **10 MiB** per actor). External callers can inspect stored keys via `GET /v1/actors/{actor}/store`. After compaction, Acentric automatically reminds the model which `store` keys exist.
- **Machine-enabled actors (`machine: true`):** Have a persistent filesystem directory (`$ACTOR_DIR`) on their machine — separate from their working directory `cwd` — for notes, scripts, and scratch artifacts.

---

## Interrupt, abort & retry

| Operation | Endpoint | Behavior |
| --- | --- | --- |
| **Interrupt** | `POST /v1/actors/{actor}/interrupt` | Cancels the current turn cleanly (`lastTurn.end == "interrupted"`). Leaves queued mailbox inputs and running background tasks intact. |
| **Abort** | `POST /v1/actors/{actor}/abort` | Hard-stops the current turn, terminates running background tasks, cascades abort to direct subagents, and marks waiting mailbox inputs quiet so nothing restarts automatically. |
| **Retry** | `POST /v1/actors/{actor}/retry` | Re-runs a turn whose `lastTurn.end == "failed"` (for example, after rotating an expired API key or waiting out a provider outage). Returns `409 conflict` if the actor's last turn didn't fail. |

---

## Next

- [Inputs, Turns, Durability & Compaction](./turns-and-durability.md)
- [Tools, Code Mode, MCP & Web Search](./tools-and-mcp.md)
