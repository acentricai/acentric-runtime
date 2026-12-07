# Server: Auth, API Keys, Usage, Search & Operations

This spec defines the single-owner authentication model, 3-scope API keys (`engine`, `agent`, `actor`), authenticated at-rest secret sealing, fallback web search configuration, usage & live stats, immutable audit logs, backups, and self-updates (server + machine daemons + sandbox templates).

## 1. Single-Owner Auth & Sessions

- `[SRV-001]` `POST /v1/setup` accepts `{ token, email, password }`, creates the single owner account when no owner exists and `token` matches the server's one-time setup token, returns `201 Created` with `{ owner, session }`, and sets an `HttpOnly`, `SameSite=Lax` `acentric_session` cookie. Invalid/missing setup tokens return `401 unauthorized`; calling `/v1/setup` after an owner already exists returns `409 conflict`. Passwords shorter than 8 characters or invalid emails return `400 invalid_request`.
- `[SRV-002]` `POST /v1/sign-in` accepts `{ email, password }`, verifies the password against the stored Argon2id hash in constant time, returns `200 OK` with `{ owner, session }`, and sets the `acentric_session` cookie. Unknown email or wrong password returns `401 unauthorized`.
- `[SRV-003]` `POST /v1/sign-out` requires an authenticated owner session, revokes that session immediately, clears the `acentric_session` cookie, and returns `204 No Content`. Subsequent requests using the revoked cookie return `401 unauthorized`.
- `[SRV-004]` `GET /v1/me` requires authentication and returns `200 OK` with the active `Principal`: `{ kind: "owner", email, session }` for an owner session, or `{ kind: "key", id, name, scope, permissions }` for an API key. Unauthenticated requests return `401 unauthorized`.
- `[SRV-005]` `POST /v1/me/password` requires an owner session (`403 forbidden` for API keys), accepts `{ currentPassword, newPassword }`, verifies `currentPassword` (`401 unauthorized` on mismatch, `400 invalid_request` if `newPassword` < 8 chars), updates the stored password hash, revokes all *other* active owner sessions while keeping the caller's current session valid, and returns `204 No Content`.
- `[SRV-006]` `GET /v1/sessions` returns `200 OK` with `{ items: Session[] }` (metadata only, never raw session tokens) and `DELETE /v1/sessions/{session}` revokes a specific owner session (`204 No Content`, or `404 not_found` if absent). Both endpoints require an owner session (`403 forbidden` for API keys).

## 2. Scoped API Keys

API keys carry one of three scopes:

- `engine` (`{ "kind": "engine" }`) — whole-engine service key. Valid permissions: `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `machines:manage`, `machines:run`, `accounts:manage`, `usage:read`, `keys:manage`, `audit:read`, `ops:manage`.
- `agent` (`{ "kind": "agent", "agent": "<AgentId>" }`) — scoped to one agent and its actors. Valid permissions: `agents:read`, `agents:deploy`, `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read`.
- `actor` (`{ "kind": "actor", "actor": "<ActorId>" }`) — scoped to one actor (and its subagents). Valid permissions: `secrets:write`, `actors:read`, `actors:write`, `actors:send`, `actors:stop`, `usage:read`.

Clauses:

- `[SRV-007]` `POST /v1/keys` accepts `{ name, scope, permissions?, expiresAt? }`, validates `name`, `scope`, and that every requested permission is valid for `scope` (`400 invalid_request` otherwise; omitting `permissions` grants all valid permissions for that scope), stores only the SHA-256 hash of the generated token (`ac_...`), and returns `201 Created` with `{ key: ApiKey, token: string }`. The full token is returned **once** on creation and never retrievable again.
- `[SRV-008]` `GET /v1/keys` returns `200 OK` with `{ items: ApiKey[], nextCursor }` (newest first, optional `limit` and `cursor` query parameters) and `GET /v1/keys/{key}` returns `200 OK` with `ApiKey` (`404 not_found` if absent). Returned objects expose only the short display `prefix`, never the full token or hash.
- `[SRV-009]` `DELETE /v1/keys/{key}` revokes an API key immediately and returns `204 No Content` (`404 not_found` if absent). Subsequent requests presenting that token return `401 unauthorized`.
- `[SRV-010]` `Authorization: Bearer <token>` authenticates valid, non-expired, non-revoked API keys and updates `lastUsedAt` on use. Expired or unknown bearer tokens return `401 unauthorized`.
- `[SRV-011]` Scope & permission enforcement: `owner` sessions hold full authority. API key requests are checked against both `scope` and `permissions` — calling `/v1/keys` requires `scope.kind == "engine"` and `keys:manage`, returning `403 forbidden` for `agent` keys, `actor` keys, or `engine` keys lacking `keys:manage`.

## 3. Authenticated At-Rest Secret Sealing

- `[SRV-012]` Sensitive values persisted by the server are sealed with authenticated encryption (`AES-256-GCM`, 32-byte key, random 12-byte nonce per encryption). Encrypting the same plaintext twice produces distinct ciphertexts, raw plaintext never appears in ciphertext, and decryption rejects tampered ciphertext or a mismatched key.

## 4. Fallback Web Search Configuration

- `[SRV-013]` `GET /v1/settings/search` returns `200 OK` with `{ provider, source: "api" | "env" | "none", updatedAt }` (never the API key). `PUT /v1/settings/search` accepts `{ provider: "exa" | "tavily" | "brave", apiKey }`, seals `apiKey` at rest, and overrides `ACENTRIC_SEARCH_PROVIDER` / `ACENTRIC_SEARCH_API_KEY` env vars without restart (`200 SearchSettings`). `DELETE /v1/settings/search` clears API settings and reverts to env fallback (`204`). Requires `owner` session or `engine` key with `ops:manage` (`403 forbidden` otherwise).

## 5. Usage Tracking & Live Stats

- `[SRV-014]` Immutable model call recording: every model call (`kind: "turn" | "compaction"`, succeeded or failed) is recorded immutably with `id` (`usg_...`), `actor`, `root` (top-most ancestor of subagent tree), `agent`, `version` (deployment version), `account`, `provider`, `model`, `kind`, `failed`, `failure` (normalized `FailureKind` when failed), token counts (`totalInput`, `input`, `cachedInput`, `cacheWrite`, `output`, `reasoning`), `webSearches`, `cost` + `costSource` (`reported` | `estimated` | `null` for plan/unpriced), `durationMs`, and `at`. Usage records survive deletion of the actor, agent, or account.
- `[SRV-015]` Usage aggregation & call log: `GET /v1/usage` returns `200 UsageReport` with `totals` and optional `groups` (`?by=` and `?split=` across `agent`, `actor`, `root`, `account`, `provider`, `model`, `day`, `hour`, `failure`, `kind`, `version`, with optional IANA `?tz=`) and filters (`from`, `to`, `agent`, `actor`, `root`, `account`, `provider`, `model`, `kind`, `failed`). `GET /v1/usage/calls` returns paginated raw `UsageCall`s newest first (`{ items, nextCursor }`). `GET /v1/actors/{actor}/usage` returns `UsageReport` for one actor. Requires `usage:read` and enforces key scope (`engine`, `agent`, or `actor`).
- `[SRV-016]` Live engine stats: `GET /v1/stats` returns `200 EngineStats` containing actor counts (`working`, `idle`, `archived`, total and per-agent), running task counts (`bash`, `code`, `schedule`), machine counts (`connected` online/total, `sandbox` online/total), server `version`, `channel`, and `uptimeMs`. Requires `owner` session or `engine` key with `usage:read` or `ops:manage` (`403 forbidden` otherwise).

## 6. Immutable Audit Log

- `[SRV-017]` Control-plane mutation audit trail: control-plane mutations (agent deploys/rollbacks/deletes, secret/MCP/env writes/deletes, account/sandbox-account/API-key changes, machine/sandbox lifecycle/upgrades, actor deletes/aborts, search/backup/update configuration changes) append an immutable `AuditEvent` (`aud_...`) recording `at`, `principal`, `action`, `resource`, and redacted `details` (never raw secrets, API keys, or tokens).
- `[SRV-018]` Audit query & authorization: `GET /v1/audit-events` returns `200 { items: AuditEvent[], nextCursor }` newest first, supporting `?action=`, `?resource=`, `?limit=`, and `?cursor=`. Requires `owner` session or `engine` key with `audit:read` (`403 forbidden` otherwise).

## 7. Backups

- `[SRV-019]` Backup configuration & destination verification: `GET /v1/backups/settings` returns current destination (`none` | `local` | `s3`), schedule (`cron`, `tz`, `retention`), and metadata (never returning S3 secret keys). `PUT /v1/backups/settings` validates settings, performs a destination writability test write (`422 provider_failed` or `400 invalid_request` on failure), seals any S3 credentials at rest, and persists without restart (`200 BackupSettings`). Requires `owner` or `engine` key with `ops:manage` (`403 forbidden` otherwise).
- `[SRV-020]` Backup execution & history: `POST /v1/backups` writes a consistent SQLite snapshot + blob store archive (`tar.gz` with SHA-256 digest & manifest) to the configured destination (`409 conflict` when destination is `none`), records the `Backup` (`bkp_...`), and returns `201 Backup`. `GET /v1/backups` lists recorded backups newest first alongside `last`. Requires `owner` or `engine` key with `ops:manage` (`403 forbidden` otherwise).

## 8. Self-Updates: Server, Machine Daemons & Sandbox Templates

- `[SRV-021]` Server release discovery & update requests: `GET /v1/updates` returns `200 Updates` with current `version`, `channel`, available `releases` (re-fetching from the release feed on `?refresh=true`), and any pending `request`. `POST /v1/updates/request` validates the target version and creates/replaces a pending update request (`immediate` or `scheduledAt`); `DELETE /v1/updates/request` cancels a pending request (`200 Updates`). Requires `owner` or `engine` key with `ops:manage` (`403 forbidden` otherwise).
- `[SRV-022]` Bundled `acentric-machine` binary downloads: `GET /downloads/machine/{os}/{arch}/acentric-machine` and `GET /downloads/machine/{os}/{arch}/acentric-machine.sha256` serve the server's matching `acentric-machine` binary and its SHA-256 digest (`404 not_found` when unavailable).
- `[SRV-023]` Single & bulk machine daemon upgrades: `POST /v1/machines/{machine}/upgrade` instructs one online machine daemon over WS to download, verify SHA-256, and apply the server's version (`409 machine_offline` if offline); `POST /v1/machines/upgrade` bulk-upgrades all outdated online machines (`200 { items: MachineUpdate[] }`). Requires `owner` or `engine` key with `machines:manage` or `ops:manage` (`403 forbidden` otherwise).
- `[SRV-024]` Sandbox template rebuild: `POST /v1/sandbox-accounts/{account}/templates/{template}/rebuild` rebuilds an existing snapshot template with the server's current `acentric-machine` binary and returns `202 Accepted` with the updated `SandboxTemplate`. Requires `owner` or `engine` key with `machines:manage` or `ops:manage` (`403 forbidden` otherwise).
