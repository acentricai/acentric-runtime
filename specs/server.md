# Server: Auth, API Keys & Storage Invariants

This spec defines the single-owner authentication model, 3-scope API keys (`engine`, `agent`, `actor`), and authenticated at-rest secret sealing.
*(Usage, live stats, fallback web search, backups, audit logs, and self-updates will be appended to this spec in Milestones 5 & 7.)*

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
