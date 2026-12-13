---
title: Actor Inputs, Events, Messages & Controls
description: Endpoints for sending inputs, reading conversations, streaming SSE events, fetching blobs/store/subagents, controlling turns, compaction, and tasks.
---

# Actor Inputs, Events, Messages & Controls

## Inputs & Mailbox

### `POST /v1/actors/{actor}/inputs`

Validates and transforms an input via the agent's declared input handler, enqueues it in the actor's mailbox, and wakes an `idle` actor. Deduplicates by `externalId`. **Auth:** Owner, `engine`, `agent`, or `actor` key with `actors:send`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `type` | `string` | Yes | Declared input type name on the actor's current deployment. |
| `payload` | `any` | Yes | JSON payload validated by the input's schema. |
| `externalId` | `string` | No | Caller idempotency key unique per actor. |

**Response `202`**

```json
{
  "input": {
    "id": "inp_...",
    "actor": "act_...",
    "type": "message",
    "payload": { "text": "Hello" },
    "externalId": "msg-001",
    "status": "pending",
    "createdAt": 1765432100000,
    "deliveredAt": null
  },
  "status": "accepted"
}
```

- `status`: `"accepted"` | `"duplicate"`
- `input.status`: `"pending"` | `"delivered"` | `"quiet"`

**Errors:** `400 unknown_input`, `400 invalid_input`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_archived`, `503 unavailable`.

---

### `GET /v1/actors/{actor}/inputs`

Lists actor mailbox inputs (newest first, cursor-paginated). **Auth:** `actors:read`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `pending` | `boolean` | Set `true` to list only pending inputs. |
| `limit` | `integer` | Page size (default `50`). |
| `cursor` | `string` | Pagination cursor. |

**Response `200`**

```json
{
  "items": [ /* ActorInput[] */ ],
  "nextCursor": null
}
```

---

## Messages, Events & Attachments

### `GET /v1/actors/{actor}/messages`

Lists persisted conversation entries with monotonic `seq`. **Auth:** `actors:read`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `after` | `integer` | Return entries with `seq > after`. |
| `before` | `integer` | Return entries with `seq < before`. |
| `order` | `string` | `"asc"` (default) or `"desc"`. |
| `limit` | `integer` | Page size (default `50`). |
| `cursor` | `string` | Pagination cursor. |

**Response `200`**

```json
{
  "items": [
    {
      "seq": 1,
      "role": "input",
      "data": {},
      "createdAt": 1765432100000,
      "leftOut": false
    }
  ],
  "nextCursor": null
}
```

- `role`: `"input"` | `"notice"` | `"assistant"` | `"tool"` | `"native"` | `"compaction"`
- `leftOut`: `true` on entries from a refused turn (kept for history, never re-sent to models).

---

### `GET /v1/actors/{actor}/events`

Streams `text/event-stream` (SSE) of persisted whole messages and live actor status changes. **Auth:** `actors:read`.

**Query Parameters / Headers**

| Param / Header | Type | Description |
| --- | --- | --- |
| `after` | `integer` | Replay entries with `seq > after` before streaming live events. |
| `Last-Event-ID` (header) | `integer` | Standard SSE resume header (same semantics as `?after=`). |

**Event Stream Format**

```text
id: 12
event: message
data: {"type":"message","entry":{"seq":12,"role":"assistant","data":{...},"createdAt":1765432100000}}

event: status
data: {"type":"status","status":"idle","lastTurn":{"end":"ok","at":1765432100120},"pendingInputs":0}
```

---

### `GET /v1/actors/{actor}/blobs/{digest}`

Downloads raw bytes of a content-addressed blob linked to this actor (e.g. uploaded attachments or `show` images). **Auth:** `actors:read`.

**Response `200`** — Raw binary body with stored `Content-Type`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found` (actor or blob not linked to this actor).

---

### `GET /v1/actors/{actor}/store`

Reads entries from an actor's Code Mode KV `store`. **Auth:** `actors:read`.

**Query Parameters:** `key?` (filter to one exact key).

**Response `200`**

```json
{
  "items": [
    { "key": "checkpoint", "value": { "step": 3 }, "updatedAt": 1765432100000 }
  ]
}
```

---

### `GET /v1/actors/{actor}/subagents`

Lists direct child actors spawned by `{actor}`. **Auth:** `actors:read`.

**Response `200`** — `ActorListResponse` (`{ items: Actor[], nextCursor }`).

---

## Turn Controls & Compaction

### `POST /v1/actors/{actor}/interrupt`

Cleanly cancels the active turn (`lastTurn.end = "interrupted"`), keeping pending mailbox inputs and running background tasks. **Auth:** `actors:stop`.

**Response `200`** — `Actor`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `POST /v1/actors/{actor}/abort`

Hard-stops the active turn, stops all running tasks and direct subagents, and marks waiting mailbox inputs `quiet`. **Auth:** `actors:stop`.

**Response `200`**

```json
{
  "actor": { /* Actor */ },
  "interrupted": true,
  "tasks": 2,
  "agents": 1
}
```

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `POST /v1/actors/{actor}/retry`

Re-runs a turn that ended with `lastTurn.end === "failed"`. **Auth:** `actors:send`.

**Response `200`** — `Actor`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict` (last turn did not fail or ended with `reasoning_deadline_exceeded`, which requires new input), `409 actor_busy`, `409 actor_archived`.

---

### `POST /v1/actors/{actor}/compact`

Manually compacts an `idle` actor's conversation history without deleting raw messages. **Auth:** `actors:write`.

**Response `200`**

```json
{
  "compacted": true,
  "compaction": {
    "id": "cmp_...",
    "actor": "act_...",
    "atSeq": 48,
    "kind": "older",
    "replacement": [ /* provider blocks or summary */ ],
    "keepFromSeq": 40,
    "createdAt": 1765432100000
  }
}
```

- Returns `{ "compacted": false }` when all messages are recent, nothing changed since the last compaction, or the provider compacts `inside`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_busy`, `409 actor_archived`, `422 provider_failed`.

---

### `GET /v1/actors/{actor}/compactions`

Lists persisted compaction checkpoints for an actor. **Auth:** `actors:read`.

**Response `200`**

```json
{
  "items": [ /* Compaction[] */ ]
}
```

---

## Tasks & Schedules

### `GET /v1/actors/{actor}/tasks`

Lists all `code` (`s1`), `bash` (`b1`), and `schedule` (`t1`) tasks for an actor. **Auth:** `actors:read`.

**Response `200`**

```json
{
  "items": [
    {
      "id": "t1",
      "actor": "act_...",
      "kind": "schedule",
      "label": "daily check",
      "status": "running",
      "runs": 3,
      "maxRuns": 0,
      "nextRunAt": 1765518500000,
      "consecutiveErrors": 0,
      "error": "",
      "createdAt": 1765432100000,
      "updatedAt": 1765432200000
    }
  ]
}
```

- `kind`: `"code"` | `"bash"` | `"schedule"`
- `status`: `"running"` | `"done"` | `"failed"` | `"stopped"` | `"lost"`

---

### `GET /v1/actors/{actor}/tasks/{task}`

Reads full details of a single task including `spec`, `result`, and `logs`. **Auth:** `actors:read`.

**Response `200`** — `TaskDetail` (extends `Task` with `spec`, `result`, `logs`).

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `POST /v1/actors/{actor}/tasks/{task}/stop`

Stops a running background task or cancels an active schedule. **Auth:** `actors:stop`.

**Response `200`** — `Task`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.
