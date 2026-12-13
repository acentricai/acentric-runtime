---
title: Actors & Sub-Resources
description: Endpoints for creating, reading, updating, archiving, and deleting actors, plus managing actor secrets, MCP servers, and machine env variables.
---

# Actors & Sub-Resources

## Objects

### `Actor`

```json
{
  "id": "act_...",
  "name": "acme-support",
  "externalId": "customer:acme",
  "agent": "agt_...",
  "deployment": { "id": "dep_...", "version": 1 },
  "pinned": false,
  "behind": null,
  "model": {
    "provider": "anthropic",
    "id": "claude-sonnet-5-5",
    "reasoning": "medium"
  },
  "accounts": { "anthropic": "acc_..." },
  "configuration": { "shop": "Acme" },
  "machine": { "id": "mch_...", "cwd": "~/work/acme", "env": ["GITHUB_TOKEN"] },
  "secrets": ["SHOP_API_KEY"],
  "mcps": [
    {
      "name": "docs",
      "url": "https://docs-mcp.example.com/mcp",
      "description": "Search docs",
      "headers": ["Authorization"],
      "updatedAt": 1765432100000
    }
  ],
  "parent": null,
  "status": "idle",
  "lastTurn": { "end": "ok", "at": 1765432200000 },
  "pendingInputs": 0,
  "createdAt": 1765432100000,
  "archivedAt": null
}
```

- `status`: `"idle"` | `"working"` | `"archived"`
- `lastTurn.end`: `"ok"` | `"failed"` | `"interrupted"` | `"refused"`
- `behind`: `null` or `{ "deployment": { "id": "dep_...", "version": 2 }, "reason": "..." }`
- `parent`: `null` or `{ "id": "act_...", "name": "researcher-1" }`
- `secrets`, `machine.env`, and `mcps[].headers` return **names only**, never sealed values.

---

## Actor CRUD & Lifecycle

### `POST /v1/agents/{agent}/actors`

Creates a new actor in `idle` state. If `externalId` already exists on this agent, returns the existing actor unchanged (`200`, `created: false`). **Auth:** Owner, `engine` key, or `agent` key with `actors:write`.

**Path Parameters:** `agent` (ID or name)

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `model` | `object` | Yes | Set `provider`, `id` and either a `reasoning` level (`low`, `medium`, `high`, `xhigh`, `max`) or `reasoningMode: "persistent"` (OpenAI `gpt-6.3-astra` only). |
| `name` | `string` | No | Optional display name. |
| `externalId` | `string` | No | Caller-defined idempotency key unique per agent. |
| `version` | `integer` | No | Pin to a specific deployment version. Omit to follow `activeDeployment`. |
| `accounts` | `Record<string, string>` | No | Map of `provider -> acc_...` overriding provider defaults. |
| `configuration` | `object` | No | Validated by the agent's `configuration` schema. |
| `machine` | `object` | Conditional | Required iff `agent.machine === true`: `{ "id": "<mch_ or name>", "cwd": "string", "env"?: Record<string, string> }`. |
| `secrets` | `Record<string, string>` | No | Per-actor overrides for declared agent secrets (sealed at rest). |
| `mcps` | `Record<string, object>` | No | Allowed iff `agent.mcp === true`: `{ [name]: { "url": "string", "description"?: "string", "headers"?: Record<string, string> } }`. |

**Response `201` (created) / `200` (existing `externalId`)**

```json
{
  "actor": { /* Actor */ },
  "created": true
}
```

**Errors:** `400 invalid_request`, `400 invalid_configuration`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `503 unavailable` (e.g. `webSearch: true` without native or fallback search).

---

### `GET /v1/actors`

Lists actors (newest first, cursor-paginated). **Auth:** Owner, `engine` key, `agent` key, or `actor` key with `actors:read`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `agent` | `string` | Filter by agent ID or name. |
| `provider` | `string` | Filter by model provider ID. |
| `status` | `string` | `idle` \| `working` \| `archived`. |
| `name` | `string` | Filter by actor name. |
| `externalId` | `string` | Filter by exact `externalId`. |
| `parent` | `string` | Filter to direct subagents of `act_...`. |
| `limit` | `integer` | Page size (default `50`). |
| `cursor` | `string` | Pagination cursor. |

**Response `200`**

```json
{
  "items": [ /* Actor[] */ ],
  "nextCursor": null
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`.

---

### `GET /v1/actors/{actor}`

Reads one actor. **Auth:** Owner, `engine`, `agent`, or `actor` key with `actors:read`.

**Response `200`** — `Actor`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `PATCH /v1/actors/{actor}`

Updates actor properties. `accounts` can be updated anytime (even while `working`); updating `name`, `model`, `configuration`, or `version` requires `status === "idle"`. **Auth:** Owner, `engine`, `agent`, or `actor` key with `actors:write`.

**Request Body**

| Field | Type | Description |
| --- | --- | --- |
| `name` | `string \| null` | Update or clear display name (`idle` only). |
| `model` | `object` | Partial update while idle. Supply `provider` with `id` to switch providers. Setting `reasoning` or `reasoningMode` clears the other field. |
| `configuration` | `object \| null` | Replacement configuration validated by schema (`idle` only). |
| `version` | `integer \| "active"` | Pin to version `N` or pass `"active"` to follow active deployment (`idle` only). |
| `accounts` | `Record<string, string \| null>` | Set `provider -> acc_...`, or `null` to revert to provider default (allowed while `working`). |

**Response `200`** — `Actor`.

**Errors:** `400 invalid_request`, `400 invalid_configuration`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_busy`, `409 actor_archived`, `503 unavailable`.

---

### `POST /v1/actors/{actor}/archive`

Transitions an `idle` actor to `archived`. **Auth:** Owner, `engine`, `agent`, or `actor` key with `actors:write`.

**Response `200`** — `Actor`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_busy`.

---

### `POST /v1/actors/{actor}/unarchive`

Transitions an `archived` actor back to `idle`. **Auth:** Owner, `engine`, `agent`, or `actor` key with `actors:write`.

**Response `200`** — `Actor`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `DELETE /v1/actors/{actor}`

Permanently deletes an actor and cascades to its subagents, inputs, messages, store, and secrets. Requires `status === "archived"` unless `?force=true`. **Auth:** Owner, `engine`, `agent`, or `actor` key with `actors:write`.

**Query Parameters:** `force?` (`boolean`).

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict`.

---

## Actor Secrets

Mutable anytime (even while `working`); rejected on `archived` actors (`409 actor_archived`). Secret names must be declared in `agent.secrets`.

### `GET /v1/actors/{actor}/secrets`

Lists actor-level secret override names and timestamps. **Auth:** `actors:read` or `secrets:write`.

**Response `200`**

```json
{
  "items": [{ "name": "SHOP_API_KEY", "updatedAt": 1765432100000 }]
}
```

### `PUT /v1/actors/{actor}/secrets/{name}`

Sets a sealed actor-level secret override. **Auth:** `secrets:write`.

**Request Body:** `{ "value": "string" }`

**Response `204`** — Empty body.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_archived`.

### `DELETE /v1/actors/{actor}/secrets/{name}`

Removes an actor-level secret override (falls back to agent secret). **Auth:** `secrets:write`.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_archived`.

---

## Actor MCP Servers

Requires `agent.mcp === true`. Mutable anytime (even while `working`); appends a quiet `<notice>` without waking an idle actor.

### `GET /v1/actors/{actor}/mcps`

Lists attached MCP servers (header names only, never values). **Auth:** `actors:read`.

**Response `200`**

```json
{
  "items": [
    {
      "name": "docs",
      "url": "https://docs-mcp.example.com/mcp",
      "description": "Search docs",
      "headers": ["Authorization"],
      "updatedAt": 1765432100000
    }
  ]
}
```

### `PUT /v1/actors/{actor}/mcps/{name}`

Attaches or replaces a Streamable HTTP MCP server on the actor. **Auth:** `actors:write`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `url` | `string` | Yes | HTTP(S) endpoint URL. |
| `description` | `string` | No | Short description shown to the model when discovering servers. |
| `headers` | `Record<string, string>` | No | Static headers (sealed at rest). |

**Response `200`** — `ActorMCP`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_archived`.

### `DELETE /v1/actors/{actor}/mcps/{name}`

Detaches an MCP server from the actor. **Auth:** `actors:write`.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_archived`.

---

## Actor Machine Environment Variables

Requires `agent.machine === true`. Mutable anytime (even while `working`).

### `PUT /v1/actors/{actor}/env/{name}`

Seals and sets an environment variable injected into all `bash` commands for this actor. **Auth:** `secrets:write`.

**Request Body:** `{ "value": "string" }`

**Response `204`** — Empty body.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_archived`.

### `DELETE /v1/actors/{actor}/env/{name}`

Removes an actor machine environment variable. **Auth:** `secrets:write`.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 actor_archived`.
