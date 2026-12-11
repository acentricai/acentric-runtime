---
title: Sandboxes, Accounts & Templates
description: Endpoints for sandbox providers, sandbox accounts, custom disk templates, provisioning cloud sandboxes, and starting/stopping them.
---

# Sandboxes, Accounts & Templates

Routes taking `{account}`, `{template}`, or `{machine}` accept either the resource ID or its unique name.

## Objects

### `SandboxProvider`

```json
{
  "id": "boat",
  "name": "Boat",
  "idle": "provider",
  "defaultSize": "default",
  "sizes": [
    { "id": "small", "name": "Small", "vcpu": 2, "memoryGB": 4, "diskGB": 0 },
    { "id": "default", "name": "Default", "vcpu": 4, "memoryGB": 8, "diskGB": 0 },
    { "id": "large", "name": "Large", "vcpu": 8, "memoryGB": 16, "diskGB": 0 },
    { "id": "xlarge", "name": "XLarge", "vcpu": 16, "memoryGB": 32, "diskGB": 0 }
  ]
}
```

### `SandboxAccount`

```json
{
  "id": "sba_...",
  "provider": "boat",
  "name": "boat-main",
  "account": "you@example.com",
  "config": {},
  "sandboxes": 2,
  "createdAt": 1765432100000
}
```

### `SandboxTemplate`

```json
{
  "id": "tpl_...",
  "account": "sba_...",
  "name": "node-22",
  "base": false,
  "providerTemplateId": "snap_...",
  "script": "apt-get update && apt-get install -y jq",
  "status": "ready",
  "output": "...",
  "error": null,
  "createdAt": 1765432100000,
  "finishedAt": 1765432250000
}
```

- `status`: `"building"` | `"ready"` | `"failed"`

---

## Sandbox Providers

### `GET /v1/sandbox-providers`

Lists available sandbox providers and their sizes. **Auth:** Any valid session or API key.

**Response `200`** — `{ items: SandboxProvider[] }`.

### `GET /v1/sandbox-providers/{provider}`

Reads one sandbox provider (`boat`). **Auth:** Any valid session or API key.

**Response `200`** — `SandboxProvider`. **Errors:** `401 unauthorized`, `404 not_found`.

---

## Sandbox Accounts

### `POST /v1/sandbox-accounts`

Adds a sandbox provider account, validates the API key live, seals it at rest, and begins building the account's `base` template. **Auth:** Owner, or `engine` key with `machines:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `provider` | `string` | Yes | Sandbox provider ID (`boat`). |
| `name` | `string` | Yes | Unique account name. |
| `apiKey` | `string` | Yes | Provider API key. |
| `config` | `Record<string, string>` | No | Optional provider-specific settings (e.g. `baseUrl`). |

**Response `201`** — `SandboxAccount`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 name_taken`, `502 sandbox_provider_failed`.

---

### `GET /v1/sandbox-accounts`

Lists sandbox accounts. **Auth:** Owner, or `engine` key with `machines:manage`.

**Query Parameters:** `provider?` (filter by provider ID).

**Response `200`** — `{ items: SandboxAccount[] }`.

---

### `GET /v1/sandbox-accounts/{account}`

Reads one sandbox account. **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `200`** — `SandboxAccount`. **Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `PATCH /v1/sandbox-accounts/{account}`

Updates a sandbox account's name, API key, or config (validating key/config live before saving). **Auth:** Owner, or `engine` key with `machines:manage`.

**Request Body**

| Field | Type | Description |
| --- | --- | --- |
| `name` | `string` | New unique name. |
| `apiKey` | `string` | Replacement API key. |
| `config` | `Record<string, string>` | Replacement config map. |

**Response `200`** — `SandboxAccount`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 name_taken`, `502 sandbox_provider_failed`, `503 unavailable`.

---

### `DELETE /v1/sandbox-accounts/{account}`

Removes a sandbox account and its `base` template at the provider. Fails with `409 conflict` if sandboxes or custom templates still exist under it. **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict`, `502 sandbox_provider_failed`.

---

### `GET /v1/sandbox-accounts/{account}/sandboxes`

Lists sandboxes belonging to an account with live `sandbox.state` queried from the provider (`starting`, `running`, `stopping`, `stopped`, `error`, `gone`, `unknown`). **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `200`** — `{ items: Machine[] }`.

---

## Sandbox Templates

### `POST /v1/sandbox-accounts/{account}/templates`

Starts building a custom disk snapshot template from a shell script. Returns `202` immediately while the build runs asynchronously. **Auth:** Owner, or `engine` key with `machines:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | Unique template name within the account. |
| `script` | `string` | Yes | Shell script executed on a fresh builder sandbox before saving the snapshot. |

**Response `202`** — `SandboxTemplate`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 name_taken`, `503 unavailable`.

---

### `GET /v1/sandbox-accounts/{account}/templates`

Lists an account's templates (including `base`). **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `200`** — `{ items: SandboxTemplate[] }`.

---

### `GET /v1/sandbox-accounts/{account}/templates/{template}`

Reads a template including build `status`, `output`, and `error`. **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `200`** — `SandboxTemplate`. **Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `DELETE /v1/sandbox-accounts/{account}/templates/{template}`

Cancels any in-progress build and deletes the template and its saved snapshot at the provider. **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `502 sandbox_provider_failed`.

---

### `POST /v1/sandbox-accounts/{account}/templates/{template}/rebuild`

Rebuilds a template using the server's current `acentric-machine` binary. Existing snapshot stays usable until the rebuild finishes. **Auth:** Owner, or `engine` key with `machines:manage` or `ops:manage`.

**Response `202`** — `SandboxTemplate`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict` (already building), `503 unavailable`.

---

## Sandboxes & Sleep/Wake

### `POST /v1/sandboxes`

Creates a new cloud sandbox as a `Machine` (`kind: "sandbox"`) and waits up to `wait` seconds for its `acentric-machine` daemon to connect. **Auth:** Owner, or `engine` key with `machines:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `account` | `string` | Yes | Sandbox account ID (`sba_...`) or name. |
| `name` | `string` | No | Unique machine name (defaults to `sandbox-<8 hex>`). |
| `template` | `string` | No | Template ID or name (defaults to account's `base`). |
| `size` | `string` | No | Size ID (`small`, `default`, `large`, `xlarge`; defaults to provider `defaultSize`). |
| `agents` | `"*"` \| `string[]` | No | Agents allowed to bind actors to this sandbox. Defaults to none. |
| `idleTimeoutSeconds` | `integer` | No | Idle auto-sleep timeout in seconds (`60–2592000`, default `3600`). |
| `wait` | `integer` | No | Seconds to wait for daemon connection (`0–120`, default `60`). |

**Response `201`** — `Machine` (with `sandbox: SandboxDetails`).

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 name_taken`, `409 conflict` (template not ready), `502 sandbox_provider_failed`, `503 unavailable`.

---

### `POST /v1/machines/{machine}/start`

Wakes a sleeping sandbox and waits up to 90 seconds for its daemon to connect. **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `200`** — `Machine`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict` (not a sandbox or still creating), `409 machine_offline`.

---

### `POST /v1/machines/{machine}/stop`

Puts a running sandbox to sleep while preserving its disk. **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `200`** — `Machine`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict` (not a sandbox), `502 sandbox_provider_failed`.
