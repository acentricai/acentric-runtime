---
title: 4. Create & Call an Actor
description: Create a durable actor, stream its live events over SSE, send typed inputs, inspect messages and usage, and control running turns.
---

# 4. Create & Call an Actor

Now that your `assistant` agent is deployed, you can spawn an **actor** — a durable, addressable instance of that agent — and interact with it over HTTP and Server-Sent Events (SSE).

---

## 1. Create an actor

Create an actor with `POST /v1/agents/assistant/actors`. Pick a `provider` and `id` matching the model account you added in Step 2 (for example, `anthropic` / `claude-sonnet-5-5`, `openai` / `gpt-6.2-sol`, or `fireworks` / `accounts/fireworks/models/deepseek-v4p1-flash-1017`):

```sh
curl -sS "$URL/v1/agents/assistant/actors" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "name": "demo-actor",
    "externalId": "quickstart-demo-1",
    "model": {
      "provider": "anthropic",
      "id": "claude-sonnet-5-5",
      "reasoning": "medium"
    },
    "configuration": {
      "role": "concise ops assistant"
    }
  }' | jq .
```

Save the actor's ID (`act_...`) in your shell:

```sh
export ACTOR=act_...
```

> **Idempotent creation with `externalId`**
>
> Passing your own `externalId` (such as a customer ID, ticket ID, or repository slug) guarantees that calling `POST /v1/agents/{agent}/actors` again with the same `externalId` returns the existing actor (`200 OK`, `"created": false`) instead of creating a duplicate.

---

## 2. Subscribe to live events (SSE)

Open a Server-Sent Events stream for the actor. In a separate terminal (or in the background), run:

```sh
curl -sSN "$URL/v1/actors/$ACTOR/events?after=0" \
  -H "Authorization: Bearer $KEY"
```

The stream emits two event types:

- **`message`** — Every persisted entry in the actor's conversation (`input`, `assistant`, `tool`, `notice`, `compaction`), tagged with `id: <seq>`.
- **`status`** — Transitions between `idle`, `working`, and `archived`, along with how the last turn ended (`ok`, `failed`, `interrupted`, `refused`) and how many `pendingInputs` are queued in the mailbox.

If a client disconnects, reconnecting with `Last-Event-ID: <seq>` (or `?after=<seq>`) replays every missed entry in exact order before switching back to live updates — nothing is lost or duplicated.

---

## 3. Send an input

Send a typed `message` input to the actor's mailbox:

```sh
curl -sS "$URL/v1/actors/$ACTOR/inputs" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "type": "message",
    "externalId": "msg-001",
    "payload": {
      "text": "What is the current UTC time, and is https://example.com returning HTTP 200?"
    }
  }' | jq .
```

The server validates the payload against your agent's `message` schema, runs its handler, stores the input in the mailbox, and returns `202 Accepted` immediately:

```json
{
  "input": {
    "id": "inp_...",
    "type": "message",
    "externalId": "msg-001",
    "..."
  },
  "status": "accepted"
}
```

Sending the exact same `externalId` again returns `"status": "duplicate"` without running the handler or triggering a second turn — safe for webhook retries.

Watch your SSE stream: you will see `status: working`, the `input` entry, the assistant's tool calls (`current_time` and `fetch_status`), the `tool` results, the final `assistant` reply, and finally `status: idle`.

---

## 4. Read history and usage

### Conversation history

Fetch the full persisted conversation log at any time (with cursor pagination, `?after=<seq>`, `?before=<seq>`, or `?order=desc`):

```sh
curl -sS "$URL/v1/actors/$ACTOR/messages" \
  -H "Authorization: Bearer $KEY" | jq .
```

### Token usage and cost

Every model call is tracked automatically — input tokens, cached tokens, output tokens, latency, and estimated cost:

```sh
curl -sS "$URL/v1/actors/$ACTOR/usage" \
  -H "Authorization: Bearer $KEY" | jq .
```

---

## 5. Control a running actor

Actors can be controlled safely at any point in their lifecycle:

| Action | Endpoint | What it does |
| --- | --- | --- |
| **Send another input mid-turn** | `POST /v1/actors/$ACTOR/inputs` | Queues the input in the mailbox; the actor picks it up without losing its current work. |
| **Interrupt** | `POST /v1/actors/$ACTOR/interrupt` | Stops the current turn cleanly while keeping queued mailbox inputs and running background tasks intact. |
| **Abort** | `POST /v1/actors/$ACTOR/abort` | Hard-stops the current turn, cancels running tasks and subagents, and drops waiting inputs. |
| **Retry** | `POST /v1/actors/$ACTOR/retry` | Re-runs a turn that ended in `failed` (for example, after fixing an expired model account key). |
| **Switch model / provider** | `PATCH /v1/actors/$ACTOR` | Updates `model` (while `idle`), `configuration`, or `accounts` (anytime, even while `working`). |
| **Archive** | `POST /v1/actors/$ACTOR/archive` | Marks an `idle` actor read-only until unarchived (`POST .../unarchive`) or deleted (`DELETE /v1/actors/$ACTOR`). |

---

## What's next?

You now have a working Acentric server, a connected model provider, a versioned agent deployment, and a durable actor streaming live results. From here, explore the Concepts to unlock the rest of the runtime:

- [Agents & Deployments](../concepts/agents-and-deployments.md) — Input types, configuration, secrets, versioning, and rollbacks.
- [Actors, Conversations & State](../concepts/actors.md) — Multimodal attachments, blobs, per-actor KV store, and SSE streaming.
- [Inputs, Turns, Durability & Compaction](../concepts/turns-and-durability.md) — Crash recovery, `retrySafe`, and automatic context compaction.
- [Tools, Code Mode, MCP & Web Search](../concepts/tools-and-mcp.md) — Scripting with Code Mode, connecting Streamable HTTP MCP servers, and web search.
- [Machines & Sandboxes](../concepts/machines-and-sandboxes.md) — Giving actors `bash`, filesystems, and `show` image vision on your own machines or Boat sandboxes.
- [Subagents](../concepts/subagents.md) & [Schedules & Background Tasks](../concepts/schedules-and-tasks.md) — Multi-agent delegation, self-waking cron schedules, and long-running detached work.
