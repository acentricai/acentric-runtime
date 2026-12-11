---
title: Auth, Sessions & API Keys
description: Endpoints for single-owner setup, sign-in, sessions, and scoped API keys.
---

# Auth, Sessions & API Keys

## Objects

### `Owner`

```json
{
  "email": "owner@example.com",
  "createdAt": 1765432100000
}
```

### `Session`

```json
{
  "id": "ses_...",
  "createdAt": 1765432100000,
  "expiresAt": 1768024100000,
  "lastUsedAt": 1765432200000,
  "current": true
}
```

### `APIKey`

```json
{
  "id": "key_...",
  "name": "ci-deploy",
  "prefix": "ac_1a2b3c4d",
  "scope": { "kind": "agent", "agent": "agt_..." },
  "permissions": ["agents:deploy"],
  "expiresAt": null,
  "lastUsedAt": 1765432200000,
  "createdAt": 1765432100000
}
```

---

## Owner & Sessions

### `POST /v1/setup`

Creates the single server owner using the one-time `setup_token` logged on first start. Sets the `acentric_session` cookie. Permanently disabled once an owner exists. **Auth:** None.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `token` | `string` | Yes | One-time `setup_token` from server logs. |
| `email` | `string` | Yes | Owner email address. |
| `password` | `string` | Yes | Password (minimum 8 characters). |

**Response `201`**

```json
{
  "owner": { "email": "owner@example.com", "createdAt": 1765432100000 },
  "session": { "id": "ses_...", "createdAt": 1765432100000, "expiresAt": 1768024100000, "lastUsedAt": null, "current": true }
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `409 conflict` (owner already exists).

---

### `POST /v1/sign-in`

Authenticates the owner and sets the `acentric_session` cookie. Rate-limited on failed attempts. **Auth:** None.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `email` | `string` | Yes | Owner email. |
| `password` | `string` | Yes | Owner password. |

**Response `200`** — Same shape as `POST /v1/setup` (`{ owner, session }`).

**Errors:** `400 invalid_request`, `401 unauthorized`, `429 rate_limited`.

---

### `POST /v1/sign-out`

Ends the current owner session and clears `acentric_session`. **Auth:** Owner session.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`.

---

### `GET /v1/me`

Returns the authenticated principal (owner session or API key). **Auth:** Any valid session or API key.

**Response `200` (Owner)**

```json
{
  "kind": "owner",
  "email": "owner@example.com",
  "session": "ses_..."
}
```

**Response `200` (API Key)**

```json
{
  "kind": "key",
  "id": "key_...",
  "name": "ci-deploy",
  "scope": { "kind": "agent", "agent": "agt_..." },
  "permissions": ["agents:deploy"]
}
```

**Errors:** `401 unauthorized`.

---

### `POST /v1/me/password`

Changes the owner password and revokes all other active sessions. **Auth:** Owner session.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `currentPassword` | `string` | Yes | Current password. |
| `newPassword` | `string` | Yes | New password (minimum 8 characters). |

**Response `204`** — Empty body.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`.

---

### `GET /v1/sessions`

Lists active owner sessions. **Auth:** Owner session.

**Response `200`**

```json
{
  "items": [
    { "id": "ses_...", "createdAt": 1765432100000, "expiresAt": 1768024100000, "lastUsedAt": 1765432200000, "current": true }
  ]
}
```

**Errors:** `401 unauthorized`, `403 forbidden`.

---

### `DELETE /v1/sessions/{session}`

Revokes a specific owner session. **Auth:** Owner session.

**Path Parameters:** `session` (`ses_...`)

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

## Scoped API Keys

### `POST /v1/keys`

Creates a scoped API key. The plaintext `token` (`ac_...`) is returned **once**. **Auth:** Owner, or `engine` key with `keys:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | Human-readable key name. |
| `scope` | `object` | Yes | `{ "kind": "engine" }`, `{ "kind": "agent", "agent": "<id>" }`, or `{ "kind": "actor", "actor": "<id>" }`. |
| `permissions` | `string[]` | No | Subset of permissions allowed for `scope.kind`. Omit to grant all permissions for that scope. |
| `expiresAt` | `integer` | No | Expiration timestamp (Unix ms). |

**Valid permissions by scope:**

- **`engine`**: `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `machines:manage`, `machines:run`, `accounts:manage`, `usage:read`, `keys:manage`, `audit:read`, `ops:manage`
- **`agent`**: `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read`
- **`actor`**: `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read`

**Response `201`**

```json
{
  "key": {
    "id": "key_...",
    "name": "ci-deploy",
    "prefix": "ac_1a2b3c4d",
    "scope": { "kind": "agent", "agent": "agt_..." },
    "permissions": ["agents:deploy"],
    "expiresAt": null,
    "lastUsedAt": null,
    "createdAt": 1765432100000
  },
  "token": "ac_..."
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found` (target agent/actor does not exist).

---

### `GET /v1/keys`

Lists API keys (newest first, cursor-paginated). Never returns raw tokens. **Auth:** Owner, or `engine` key with `keys:manage`.

**Query Parameters:** `limit?` (default `50`), `cursor?`.

**Response `200`**

```json
{
  "items": [ /* APIKey[] */ ],
  "nextCursor": null
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`.

---

### `GET /v1/keys/{key}`

Reads metadata for a single API key. **Auth:** Owner, or `engine` key with `keys:manage`.

**Path Parameters:** `key` (`key_...`)

**Response `200`** — `APIKey`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `DELETE /v1/keys/{key}`

Revokes an API key immediately. **Auth:** Owner, or `engine` key with `keys:manage`.

**Path Parameters:** `key` (`key_...`)

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.
