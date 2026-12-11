---
title: Machines, Commands, Files & Upgrades
description: Endpoints for managing connected machines, daemon enrolment, WebSocket connections, operator commands and files, fleet upgrades, and binary downloads.
---

# Machines, Commands, Files & Upgrades

Routes taking `{machine}` accept either the machine's ID (`mch_...`) or unique name.

## Objects

### `Machine`

```json
{
  "id": "mch_...",
  "name": "build-box",
  "kind": "connected",
  "agents": ["agt_..."],
  "enrolled": true,
  "online": true,
  "os": "linux",
  "arch": "amd64",
  "home": "/home/user",
  "hostname": "build-01",
  "version": "0.0.1",
  "current": true,
  "sandbox": null,
  "createdAt": 1765432100000,
  "enrolledAt": 1765432105000,
  "lastSeenAt": 1765432500000
}
```

- `kind`: `"connected"` | `"sandbox"`
- `agents`: `"*"` or `string[]` (agent IDs)
- `sandbox`: `null` for connected machines, or `SandboxDetails` for sandboxes.

### `MachineCommand`

```json
{
  "id": "cmd_...",
  "machine": "mch_...",
  "command": "uname -a",
  "cwd": "~",
  "timeout": null,
  "status": "exited",
  "exit": 0,
  "ranMs": 14,
  "bytes": 62,
  "lines": 1,
  "tail": "Linux build-01 ...\n",
  "log": "/home/user/.acentric-machine/tasks/_machine/cmd_.../output.log",
  "startedAt": 1765432100000,
  "endedAt": 1765432100014
}
```

- `status`: `"starting"` | `"running"` | `"exited"` | `"stopped"` | `"failed"` | `"lost"`

---

## Machines

### `POST /v1/machines`

Registers a connected machine and issues a one-time enrolment token. **Auth:** Owner, or `engine` key with `machines:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | Yes | Unique machine name. |
| `agents` | `"*"` \| `string[]` | No | Agents allowed to run actors on this machine (by ID or name). Defaults to none (`[]`). |

**Response `201`**

```json
{
  "machine": { /* Machine */ },
  "token": "...",
  "expiresAt": 1765435700000
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `409 name_taken`.

---

### `GET /v1/machines`

Lists both connected machines and sandboxes. **Auth:** Owner, or `engine` key with `machines:manage` or `machines:run`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `name` | `string` | Filter by exact name. |
| `kind` | `string` | `"connected"` \| `"sandbox"`. |
| `account` | `string` | Filter sandboxes by sandbox account ID. |
| `agent` | `string` | Comma-separated agent IDs/names (max 100); returns machines used by their non-archived actors. |
| `actor` | `string` | Comma-separated actor IDs (max 100); returns machines those actors use. |

**Response `200`**

```json
{
  "items": [ /* Machine[] */ ]
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `GET /v1/machines/{machine}`

Reads one machine. **Auth:** Owner, or `engine` key with `machines:manage` or `machines:run`.

**Response `200`** — `Machine`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `PATCH /v1/machines/{machine}`

Renames a machine, updates its allowed agents, or updates a sandbox's idle timeout. **Auth:** Owner, or `engine` key with `machines:manage`.

**Request Body**

| Field | Type | Description |
| --- | --- | --- |
| `name` | `string` | New unique name. |
| `agents` | `"*"` \| `string[]` | Updated allowed agents (existing actors on the machine remain). |
| `idleTimeoutSeconds` | `integer` | Sandbox only: `60` to `2592000`. |

**Response `200`** — `Machine`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 name_taken`.

---

### `DELETE /v1/machines/{machine}`

Deletes a machine (and deletes a sandbox at its provider first). Closes any active daemon connection. **Auth:** Owner, or `engine` key with `machines:manage`.

**Query Parameters:** `force?` (`boolean`) — delete even if sandbox provider deletion fails.

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `502 sandbox_provider_failed`.

---

## Enrolment & Daemon Connection

### `POST /v1/machines/{machine}/token`

Issues a new one-time enrolment token for a connected machine, invalidating any prior token. **Auth:** Owner, or `engine` key with `machines:manage`.

**Response `200`** — `{ machine, token, expiresAt }`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict` (machine is a sandbox).

---

### `POST /v1/machines/{machine}/enrol`

Enrols `acentric-machine` by exchanging its one-time token for its Ed25519 public key. **Auth:** One-time token in body (no session or API key).

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `token` | `string` | Yes | Unexpired one-time enrolment token. |
| `publicKey` | `string` | Yes | Base64-encoded 32-byte Ed25519 public key. |

**Response `200`**

```json
{
  "id": "mch_..."
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `404 not_found`.

---

### `GET /v1/machines/{machine}/connect`

WebSocket endpoint for enrolled `acentric-machine` daemons. Authenticates via Ed25519 challenge-nonce signature (`challenge` → `auth` → `ready` → `hello`). **Auth:** Ed25519 daemon handshake (no session or API key).

**Errors:** `503 unavailable`.

---

## Direct Operator Commands

### `POST /v1/machines/{machine}/commands`

Runs a standalone command on a machine (not tied to an actor; wakes a sleeping sandbox first) and waits up to `wait` seconds for completion. **Auth:** Owner, or `engine` key with `machines:run`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `command` | `string` | Yes | Shell command executed via `bash -c`. |
| `cwd` | `string` | No | Absolute path or path from `~`. Defaults to `~`. |
| `timeout` | `integer` | No | Maximum execution seconds before termination. Omit for no limit. |
| `wait` | `integer` | No | Seconds to wait synchronously (`0–300`, default `30`). Continues in background if exceeded. |

**Response `200`** — `MachineCommand`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 machine_offline`.

---

### `GET /v1/machines/{machine}/commands`

Lists direct operator commands on a machine (newest first). **Auth:** Owner, or `engine` key with `machines:run`.

**Query Parameters:** `limit?` (default `50`).

**Response `200`** — `{ items: MachineCommand[] }`.

---

### `GET /v1/machines/{machine}/commands/{command}`

Reads a direct command, optionally waiting up to `wait` seconds for it to finish. **Auth:** Owner, or `engine` key with `machines:run`.

**Query Parameters:** `wait?` (`0–300` seconds).

**Response `200`** — `MachineCommand`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `POST /v1/machines/{machine}/commands/{command}/stop`

Requests termination of a running command and waits up to 20 seconds for it to exit. **Auth:** Owner, or `engine` key with `machines:run`.

**Response `200`** — `MachineCommand`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

## Direct File Transfer

### `GET /v1/machines/{machine}/files`

Reads up to `8 MiB` of a file from a machine. Sets `X-File-Size` header to the total file size in bytes. **Auth:** Owner, or `engine` key with `machines:run`.

**Query Parameters**

| Param | Type | Required | Description |
| --- | --- | --- | --- |
| `path` | `string` | Yes | Absolute path, path from `~`, or relative to home directory. |
| `from` | `integer` | No | Starting byte offset (default `0`). |
| `max` | `integer` | No | Max bytes to read (default and max: `8388608` / 8 MiB). |

**Response `200`** — Raw file bytes (`X-File-Size: <totalBytes>`).

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `403 machine_refused`, `404 not_found`, `409 machine_offline`.

---

### `PUT /v1/machines/{machine}/files`

Writes up to `8 MiB` from the raw request body into a file on a machine (creating parent directories automatically). **Auth:** Owner, or `engine` key with `machines:run`.

**Query Parameters**

| Param | Type | Required | Description |
| --- | --- | --- | --- |
| `path` | `string` | Yes | Destination file path. |
| `from` | `integer` | No | Starting byte offset (default `0`, truncating/creating anew). |

**Response `200`**

```json
{
  "path": "/home/user/notes.txt",
  "size": 1024
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `403 machine_refused`, `404 not_found`, `409 machine_offline`, `413 too_large`.

---

## Upgrades & Binary Downloads

### `POST /v1/machines/{machine}/upgrade`

Upgrades an online machine's `acentric-machine` binary in place to match the server's version. **Auth:** Owner, or `engine` key with `machines:manage` or `ops:manage`.

**Response `200`**

```json
{
  "machine": "mch_...",
  "name": "build-box",
  "fromVersion": "0.0.1",
  "toVersion": "0.0.2",
  "status": "upgraded",
  "error": null
}
```

- `status`: `"upgraded"` | `"current"` | `"offline"` | `"failed"`

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 machine_offline`.

---

### `POST /v1/machines/upgrade`

Sequentially upgrades every online machine whose daemon version differs from the server's version. **Auth:** Owner, or `engine` key with `machines:manage` or `ops:manage`.

**Response `200`**

```json
{
  "items": [ /* MachineUpdate[] */ ]
}
```

---

### `GET /install.sh`

Returns a POSIX shell install script pre-configured with this server's public URL to install, enrol, and connect `acentric-machine`. **Auth:** None.

**Response `200`** — `text/x-shellscript`. **Errors:** `400 invalid_request`, `404 not_found`.

---

### `GET /downloads/machine/{os}/{arch}/acentric-machine`

Downloads the `acentric-machine` binary for `os` (`darwin` | `linux`) and `arch` (`amd64` | `arm64`). Includes `X-Content-SHA256` header. **Auth:** None.

**Response `200`** — Raw executable bytes. **Errors:** `404 not_found`.

---

### `GET /downloads/machine/{os}/{arch}/acentric-machine.sha256`

Returns the hex-encoded SHA-256 checksum for the corresponding `acentric-machine` binary. **Auth:** None.

**Response `200`** — `text/plain`. **Errors:** `404 not_found`.
