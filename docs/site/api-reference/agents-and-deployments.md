---
title: Agents, Deployments & Secrets
description: Endpoints for deploying versioned agent bundles, managing agents and rollbacks, and storing agent-level secrets.
---

# Agents, Deployments & Secrets

Routes taking `{agent}` accept either the agent's ID (`agt_...`) or unique name.

## Objects

### `Agent`

```json
{
  "id": "agt_...",
  "name": "support",
  "activeDeployment": { "id": "dep_...", "version": 2 },
  "latestDeployment": { "id": "dep_...", "version": 2 },
  "createdAt": 1765432100000
}
```

### `Deployment`

```json
{
  "id": "dep_...",
  "agent": "agt_...",
  "version": 1,
  "hash": "sha256-hex...",
  "manifest": { "protocol": 1, "sdk": "0.0.1" },
  "createdAt": 1765432100000,
  "definition": {
    "providers": [{ "id": "anthropic", "compaction": {} }],
    "machine": false,
    "webSearch": false,
    "mcp": false,
    "instructions": { "kind": "static", "text": "..." },
    "configuration": { "schema": {} },
    "secrets": ["SHOP_API_KEY"],
    "tools": [
      { "name": "lookup_order", "description": "...", "schema": {}, "retrySafe": true, "codemode": false }
    ],
    "inputs": [
      { "type": "message", "schema": {} }
    ],
    "subagents": [
      { "alias": "researcher", "agent": "researcher", "description": "...", "creates": true, "schema": {} }
    ]
  }
}
```

### `SecretEntry`

```json
{
  "name": "SHOP_API_KEY",
  "updatedAt": 1765432100000
}
```

---

## Deployments

### `POST /v1/deployments`

Deploys a bundled ES module under an agent name. Creates the agent on first deploy; deduplicates identical latest SHA-256 hashes (`200`, `created: false`). **Auth:** Owner, `engine` key, or `agent` key (existing agent) with `agents:deploy`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | `string` | Yes | Agent slug (`^[a-z0-9][a-z0-9_-]{0,62}$`, cannot start with an ID prefix). |
| `manifest` | `object` | Yes | `{ "protocol": 1, "sdk"?: "string" }`. |
| `code` | `string` | Yes | Bundled ES module source code. |
| `activate` | `boolean` | No | Set `false` to deploy without changing `activeDeployment`. Default `true`. |

**Response `201` (new version) / `200` (identical to latest)**

```json
{
  "agent": { /* Agent */ },
  "deployment": { /* Deployment */ },
  "created": true,
  "unsetSecrets": ["SHOP_API_KEY"]
}
```

**Errors:** `400 invalid_request`, `400 invalid_agent`, `400 unsupported_protocol`, `401 unauthorized`, `403 forbidden`, `413 too_large`, `503 unavailable`.

---

### `GET /v1/agents/{agent}/deployments`

Lists deployments of an agent (newest first, cursor-paginated). Omits `definition`. **Auth:** Owner, `engine` key, or `agent` key with `agents:read`.

**Query Parameters:** `limit?` (default `50`), `cursor?`.

**Response `200`**

```json
{
  "items": [
    {
      "id": "dep_...",
      "agent": "agt_...",
      "version": 2,
      "hash": "...",
      "manifest": { "protocol": 1, "sdk": "0.0.1" },
      "createdAt": 1765432100000
    }
  ],
  "nextCursor": null
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `GET /v1/agents/{agent}/deployments/{deployment}`

Reads a deployment including its full `definition`. **Auth:** Owner, `engine` key, or `agent` key with `agents:read`.

**Path Parameters:** `agent` (ID or name), `deployment` (`dep_...` or version number).

**Response `200`** — `Deployment`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `GET /v1/agents/{agent}/deployments/{deployment}/code`

Returns the exact stored ES module source code for a deployment. **Auth:** Owner, `engine` key, or `agent` key with `agents:read`.

**Response `200`**

```json
{
  "code": "..."
}
```

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

## Agents

### `GET /v1/agents`

Lists deployed agents (newest first, cursor-paginated). **Auth:** Owner, `engine` key, or `agent` key with `agents:read`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `name` | `string` | Filter by exact agent name. |
| `limit` | `integer` | Page size (default `50`). |
| `cursor` | `string` | Pagination cursor. |

**Response `200`**

```json
{
  "items": [ /* Agent[] */ ],
  "nextCursor": null
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`.

---

### `GET /v1/agents/{agent}`

Reads one agent. **Auth:** Owner, `engine` key, or `agent` key with `agents:read`.

**Response `200`** — `Agent`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `PATCH /v1/agents/{agent}`

Changes the agent's active deployment version (promote or roll back). **Auth:** Owner, `engine` key, or `agent` key with `agents:deploy`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `activeVersion` | `integer` | Yes | Existing deployment version number (`1..N`). |

**Response `200`** — `Agent`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `DELETE /v1/agents/{agent}`

Deletes an agent and its deployments and secrets. **Auth:** Owner, `engine` key, or `agent` key with `agents:deploy`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `force` | `boolean` | Set `true` to delete even when actors exist (cascades deletion). |

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict` (actors exist and `force` is not `true`).

---

## Agent Secrets

### `GET /v1/agents/{agent}/secrets`

Lists agent-level secret names and update timestamps (never values). **Auth:** Owner, `engine` key, or `agent` key with `agents:read` or `secrets:write`.

**Response `200`**

```json
{
  "items": [ /* SecretEntry[] */ ]
}
```

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `PUT /v1/agents/{agent}/secrets/{name}`

Seals and stores an agent-level secret. **Auth:** Owner, `engine` key, or `agent` key with `secrets:write`.

**Path Parameters:** `agent` (ID or name), `name` (`^[A-Za-z_][A-Za-z0-9_]{0,127}$`).

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `value` | `string` | Yes | Secret value (sealed with `ACENTRIC_SECRET_KEY`). |

**Response `204`** — Empty body.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `503 unavailable` (no sealing key configured).

---

### `DELETE /v1/agents/{agent}/secrets/{name}`

Deletes an agent-level secret. **Auth:** Owner, `engine` key, or `agent` key with `secrets:write`.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.
