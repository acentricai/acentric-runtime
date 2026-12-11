---
title: Usage, Stats, Audit, Search, Backups & Updates
description: Endpoints for token usage and cost analytics, live engine stats, audit logs, fallback search configuration, automated backups, and server self-updates.
---

# Usage, Stats, Audit, Search, Backups & Updates

## Usage & Live Stats

### `GET /v1/usage`

Aggregates model call counts, tokens, latency, and USD cost with optional filtering and 1- or 2-level grouping. **Auth:** Owner, or key with `usage:read` (scoped to key's agent/actor when applicable).

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `from` | `integer` | Inclusive start timestamp (Unix ms). |
| `to` | `integer` | Exclusive end timestamp (Unix ms). |
| `agent` | `string` | Filter by agent ID or name. |
| `actor` | `string` | Filter by exact actor ID. |
| `root` | `string` | Filter by root actor ID (rolls up entire subagent tree). |
| `account` | `string` | Filter by model account ID. |
| `provider` | `string` | Filter by provider ID. |
| `model` | `string` | Filter by model ID. |
| `kind` | `string` | `"turn"` \| `"compaction"`. |
| `failed` | `boolean` | Filter to failed or succeeded calls. |
| `by` | `string` | Primary group dimension: `agent`, `actor`, `root`, `account`, `provider`, `model`, `day`, `hour`, `failure`, `kind`, `version`. |
| `split` | `string` | Secondary group dimension (same allowed values as `by`). |
| `tz` | `string` | IANA timezone for `day` / `hour` bucketing (e.g. `America/New_York`, default `UTC`). |

**Response `200`**

```json
{
  "totals": {
    "calls": 42,
    "failedCalls": 1,
    "totalInput": 182400,
    "input": 42000,
    "cacheRead": 120400,
    "cacheWrite": 20000,
    "output": 14500,
    "reasoning": 3800,
    "webSearches": 4,
    "cost": 0.4125,
    "durationMs": 51200
  },
  "by": "provider",
  "groups": [
    {
      "key": "anthropic",
      "totals": { /* UsageTotals */ }
    }
  ]
}
```

---

### `GET /v1/usage/calls`

Lists individual recorded model calls (newest first, cursor-paginated). Accepts the same filter parameters as `GET /v1/usage` plus `limit` and `cursor`. **Auth:** Owner, or key with `usage:read`.

**Response `200`**

```json
{
  "items": [
    {
      "id": "usg_...",
      "actor": "act_...",
      "root": "act_...",
      "agent": "agt_...",
      "version": 1,
      "account": "acc_...",
      "provider": "anthropic",
      "model": "claude-sonnet-5-5",
      "kind": "turn",
      "failed": false,
      "totalInput": 4200,
      "input": 1200,
      "cacheRead": 3000,
      "cacheWrite": 0,
      "output": 350,
      "reasoning": 110,
      "webSearches": 0,
      "cost": 0.00975,
      "costSource": "estimated",
      "durationMs": 1420,
      "at": 1765432100000
    }
  ],
  "nextCursor": null
}
```

---

### `GET /v1/actors/{actor}/usage`

Returns aggregate `UsageReport` totals for a single actor. **Auth:** Owner, or key with `usage:read` covering `{actor}`.

**Response `200`** — `UsageReport`.

---

### `GET /v1/stats`

Returns live runtime counters (uptime, actor counts by status & agent, running task counts, connected/sandbox machine counts). **Auth:** Owner, or `engine` key with `ops:manage`.

**Response `200`**

```json
{
  "version": "0.0.1",
  "channel": "stable",
  "uptimeMs": 86400000,
  "actors": { "working": 2, "idle": 48, "archived": 5, "total": 55 },
  "byAgent": [{ "agent": "agt_...", "counts": { "working": 2, "idle": 48, "archived": 5, "total": 55 } }],
  "tasks": { "bash": 1, "code": 0, "schedule": 7, "total": 8 },
  "machines": {
    "connected": { "online": 2, "total": 3 },
    "sandbox": { "online": 1, "total": 4 }
  }
}
```

---

## Audit Log

### `GET /v1/audit-events`

Lists immutable control-plane mutation events (newest first, cursor-paginated). Never includes secret values. **Auth:** Owner, or `engine` key with `audit:read`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `action` | `string` | Filter by action name (e.g. `deployment.created`, `secret.set`, `backup.taken`). |
| `resource` | `string` | Filter by resource ID or type. |
| `limit` | `integer` | Page size (default `50`). |
| `cursor` | `string` | Pagination cursor. |

**Response `200`**

```json
{
  "items": [
    {
      "id": "aud_...",
      "at": 1765432100000,
      "principal": { "kind": "key", "id": "key_...", "name": "ci-deploy" },
      "action": "deployment.created",
      "resource": { "type": "deployment", "id": "dep_...", "name": "support@v2" },
      "details": {}
    }
  ],
  "nextCursor": null
}
```

---

## Fallback Web Search Settings

Configures the server-wide fallback web search provider (`exa` or `tavily`) used by `webSearch: true` agents running on providers without native web search (e.g. Fireworks).

### `GET /v1/settings/search`

Reads current fallback search settings (never returns the API key). **Auth:** Owner, or `engine` key with `ops:manage`.

**Response `200`**

```json
{
  "provider": "exa",
  "source": "api",
  "updatedAt": 1765432100000
}
```

- `source`: `"api"` | `"env"` | `"none"`

---

### `PUT /v1/settings/search`

Sets the fallback search provider and seals its API key at rest. **Auth:** Owner, or `engine` key with `ops:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `provider` | `string` | Yes | `"exa"` \| `"tavily"`. |
| `apiKey` | `string` | Yes | Search provider API key. |

**Response `200`** — `SearchSettings`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `503 unavailable`.

---

### `DELETE /v1/settings/search`

Removes the API-configured fallback search settings. **Auth:** Owner, or `engine` key with `ops:manage`.

**Response `204`** — Empty body.

---

## Backups (SQLite)

All backup routes require **Owner** or an `engine` key with `ops:manage`, and return `503 unavailable` on PostgreSQL or when backups are disabled.

### `GET /v1/backups`

Lists local and bucket backups, disk safety warning (`sameDisk`), next scheduled run, and last backup result.

**Response `200`**

```json
{
  "dir": "/backups",
  "sameDisk": false,
  "bucket": { "url": "s3://my-bucket/acentric", "error": null },
  "everyMs": 86400000,
  "keep": 3,
  "next": 1765518500000,
  "last": { "ok": true, "at": 1765432100000, "name": "acentric-2026-12-11T03-00-00Z-scheduled-0.0.1.tar" },
  "items": [
    {
      "name": "acentric-2026-12-11T03-00-00Z-scheduled-0.0.1.tar",
      "kind": "scheduled",
      "version": "0.0.1",
      "createdAt": 1765432100000,
      "bytes": 18432000,
      "onServer": true,
      "inBucket": true
    }
  ]
}
```

---

### `POST /v1/backups`

Triggers an immediate manual online backup (and uploads it to the configured bucket if set).

**Response `201`** — `Backup`.

**Errors:** `401 unauthorized`, `403 forbidden`, `409 conflict` (backup already running), `503 unavailable`.

---

### `GET /v1/backups/settings`

Reads active backup settings (`source: "environment" | "api"`, never returns `secretAccessKey`).

**Response `200`**

```json
{
  "source": "api",
  "enabled": true,
  "everyMs": 86400000,
  "keep": 3,
  "dir": "/backups",
  "bucket": {
    "url": "s3://my-bucket/acentric",
    "endpoint": null,
    "region": "us-east-1",
    "accessKeyId": "AKIA..."
  },
  "changedAt": 1765432100000
}
```

---

### `PUT /v1/backups/settings`

Updates backup schedule, retention, and optional S3-compatible bucket (verifying write/delete access before saving and sealing `secretAccessKey`).

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `enabled` | `boolean` | Yes | Enable or disable scheduled backups. |
| `everyMs` | `integer` | Yes | Interval in ms (`600000` / 10m to `31536000000` / 365d). |
| `keep` | `integer` | Yes | Backups to keep per kind (`1–1000`). |
| `bucket` | `object \| null` | Yes | `null` for local only, or `{ url, endpoint?, region?, accessKeyId, secretAccessKey? }` (omit `secretAccessKey` to keep the existing secret for the same `accessKeyId`). |

**Response `200`** — `BackupSettings`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `503 unavailable`.

---

## Self-Updates

Requires **Owner** or an `engine` key with `ops:manage`.

### `GET /v1/updates`

Returns current server version, available GitHub releases, pending update request, and sidecar updater status (if `ACENTRIC_UPDATER_DIR` is configured).

**Query Parameters:** `refresh?` (`boolean`) — force a fresh fetch of the release feed.

**Response `200`**

```json
{
  "version": "0.0.1",
  "channel": "stable",
  "checkedAt": 1765432100000,
  "check": "ok",
  "error": null,
  "releases": [
    { "version": "0.0.2", "channel": "stable", "notes": "...", "publishedAt": 1765400000000 }
  ],
  "request": null,
  "updater": {
    "state": "idle",
    "version": null,
    "at": null,
    "error": null,
    "changedAt": 1765432100000
  }
}
```

---

### `POST /v1/updates/request`

Requests the sidecar updater (`ACENTRIC_UPDATER_DIR`) to apply a specific release version now or at `scheduledAt`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `version` | `string` | Yes | Target release version (e.g. `"0.0.2"`). |
| `scheduledAt` | `integer` | No | Optional scheduled time (Unix ms). |

**Response `200`** — `UpdatesResponse`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `503 unavailable`.

---

### `DELETE /v1/updates/request`

Cancels a pending update request.

**Response `200`** — `UpdatesResponse`.
