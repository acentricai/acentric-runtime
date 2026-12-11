---
title: Auth, Secrets & Security
description: Single-owner authentication, scoped API keys, AES-256-GCM secret sealing, key rotation, audit logging, and runtime isolation boundaries.
---

# Auth, Secrets & Security

Acentric is built to be self-hosted safely from day one: every sensitive value is sealed at rest with AES-256-GCM, every API call is scoped to least privilege, every mutation is logged in an immutable audit trail, and untrusted inputs and scripts run inside strict sandboxes.

---

## Single-owner auth & sessions

Every Acentric server has **one owner** who has unrestricted access to the server.

1. On first boot without an owner, `acentric-server` logs a one-time `setup_token`.
2. Call `POST /v1/setup` with `{ token, email, password }` (password ≥ 8 characters) to create the owner and receive a session cookie (`acentric_session`). Once an owner exists, `/v1/setup` is permanently disabled.
3. Subsequent sign-ins use `POST /v1/sign-in` (rate-limited against brute force) and `POST /v1/sign-out`.
4. Manage sessions with `GET /v1/sessions` and `DELETE /v1/sessions/{session}`, or rotate the password via `POST /v1/me/password` (which signs out all other sessions).

---

## Scoped API keys

For applications, webhooks, CI pipelines, and front-end services, create scoped API keys (`ac_...`) via `POST /v1/keys`. A key's raw token is returned **once** at creation — only its hash is stored.

Send keys as `Authorization: Bearer ac_...`. Check the caller's identity, scope, and permissions at any time via `GET /v1/me`.

### Bootstrap admin key

- If you set `ACENTRIC_ADMIN_KEY` (≥ 24 characters, or `ACENTRIC_ADMIN_KEY_FILE`), that key acts as a full-access root key for as long as the server is started with it (it is never written to the database).
- If neither `ACENTRIC_ADMIN_KEY` nor any database key exists on first start, the server creates one full-access key and writes it strictly to `<ACENTRIC_DATA>/first-admin-key` (never to stdout/logs). Copy it and delete the file.

### Scopes & permissions

Every API key has a **scope** (what resources it can reach) and an optional **permissions** list (what actions it can perform; omitting `permissions` grants all permissions allowed for that scope):

| Scope | Reaches | Allowed permissions |
| --- | --- | --- |
| `engine` | The entire server | `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `machines:manage`, `machines:run`, `accounts:manage`, `usage:read`, `keys:manage`, `audit:read`, `ops:manage` |
| `agent` | One specific agent and all of its actors | `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read` |
| `actor` | One specific actor and its subagents | `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read` |

Examples of least-privilege keys:

- **CI deployment key:** `scope: { kind: "agent", agent: "agt_..." }`, `permissions: ["agents:deploy"]`
- **Frontend / chat widget key:** `scope: { kind: "actor", actor: "act_..." }`, `permissions: ["actors:read", "actors:send", "actors:stop"]`
- **Ops / backup key:** `scope: { kind: "engine" }`, `permissions: ["ops:manage", "audit:read"]`

Keys can also carry an `expiresAt` timestamp (milliseconds since epoch) and can be revoked immediately via `DELETE /v1/keys/{key}`.

---

## Agent & actor secrets

Agent source code never embeds third-party API keys. Instead:

1. The agent declares an explicit allowlist of secret names: `secrets: ['STRIPE_KEY', 'GITHUB_TOKEN'] as const`.
2. Operators set defaults at the agent level (`PUT /v1/agents/{agent}/secrets/{name}`) and optional per-actor overrides (`PUT /v1/actors/{actor}/secrets/{name}` — mutable anytime, even while `working`).
3. At runtime, tools and input handlers call `await ctx.secrets.get('STRIPE_KEY')`, which resolves `actor ?? agent`. Reading an undeclared secret name is rejected; reading an unset secret throws `SecretNotSet`.
4. `GET` endpoints only ever list secret **names** and `updatedAt` timestamps — never secret values.

---

## Encryption at rest & key rotation

`ACENTRIC_SECRET_KEY` (32 random bytes, given as 64 hex characters or base64) seals every sensitive value in the database using **AES-256-GCM**:

- Agent secrets and actor secret overrides
- Model account API keys and plan OAuth tokens
- Sandbox account API keys
- Actor MCP headers and `machine.env` variables
- Fallback search API keys and API-configured backup bucket credentials

In production, pass `ACENTRIC_SECRET_KEY_FILE` (and `ACENTRIC_ADMIN_KEY_FILE`) rather than raw environment variables so secrets are not exposed via `docker inspect` or `/proc/<pid>/environ`.

> **Back up `ACENTRIC_SECRET_KEY` separately.** Backups never contain the sealing key; without it, sealed secrets in a restored backup cannot be decrypted.

### Zero-data-loss key rotation

1. Generate a new 32-byte key and start the server with `ACENTRIC_SECRET_KEY=<new>` and `ACENTRIC_SECRET_KEYS_OLD=<old>` (comma-separated if rotating across multiple generations). Existing records open using the old key; new writes seal with the new key.
2. Stop the server and re-encrypt every sealed record atomically in one pass:

```sh
acentric-server reseal
```

3. Remove the old key from `ACENTRIC_SECRET_KEYS_OLD` (keep a copy archived as long as you retain older backups sealed with it).

---

## Immutable audit log

Every administrative and state-changing mutation — deployments, rollbacks, secret writes/deletes, model accounts, API keys, machines, sandboxes, backups, search settings, and retention sweeps — is recorded in an append-only audit log readable via `GET /v1/audit-events` (newest first, never storing secret values).

---

## Execution & network isolation

Acentric enforces clear isolation boundaries across each layer:

- **Agent code (`workerd`):** Deployed TypeScript bundles run in separate V8 worker processes (`ACENTRIC_CODE_PROCESSES`) with zero access to the server's filesystem, memory, or environment variables.
- **Code Mode (`QuickJS`):** Model-written `code` scripts run inside a fresh, memory-capped (`64 MiB`) QuickJS VM with no filesystem, network, timers, or imports — reaching the outside world strictly through declared `tools.*` calls.
- **Machine commands (`acentric-machine`):** Daemon connections authenticate with Ed25519 challenge-response signatures. When commands invoke `tools call` or `tools batch`, execution happens back on the engine so agent secrets and MCP headers never touch the machine's shell environment.
- **Network egress / SSRF protection:** By default (`ACENTRIC_AGENT_NETWORK=public`), both agent `fetch()` calls and actor MCP HTTP requests validate resolved IPs at dial time and block loopback (`127.0.0.0/8`, `::1`), link-local (`169.254.0.0/16` cloud metadata), and private RFC-1918 / ULA ranges. Operators can allowlist specific internal CIDRs with `ACENTRIC_AGENT_NETWORK_ALLOW` or relax policy with `ACENTRIC_AGENT_NETWORK=any`.

---

## Next

- [Storage, Backups & Operations](./storage-and-operations.md)
