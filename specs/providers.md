# Providers, Accounts & Unified Sign-Ins

Defines LLM **providers**, configured **accounts**, unified **sign-ins**, and the internal `core.ModelProvider` contract implemented by every backend (`anthropic`, `openai`, future metered/subscription providers, and test fakes).

## 1. Providers Catalog

- `[PROV-001]` `GET /v1/providers` returns `200 OK` with `{ items: Provider[] }` listing all enabled providers (each with `id`, `name`, `auth`, `billing`, `capabilities`, `defaultModel`, and `models` catalog). `GET /v1/providers/{provider}` returns `200 OK` with `Provider`, or `404 not_found` for an unknown provider ID. Requires authentication.

## 2. Accounts

- `[PROV-002]` `POST /v1/accounts` accepts `{ provider, name, apiKey, baseUrl?, default? }` for an `api_key` provider, validates `name` and optional `baseUrl` (`http://` or `https://`, allowed only when `provider.auth.customBaseUrl == true`, else `400 invalid_request`), verifies `apiKey` against the provider before saving (`422 provider_failed` or `503 unavailable` on failure), seals credentials at rest with `core.Sealer`, never returns credentials in any response, and returns `201 Created` with `Account`. Unknown providers return `404 not_found`, sign-in-only providers return `400 invalid_request`, and duplicate account names return `409 name_taken`.
- `[PROV-003]` Account defaults: the first account added for a provider automatically becomes `default: true`; setting `default: true` on `POST` or `PATCH` atomically moves the default flag to that account; deleting the default account automatically promotes the most recently created remaining account for that provider (if any).
- `[PROV-004]` `GET /v1/accounts` returns `200 OK` with `{ items: Account[], nextCursor }` (newest first, filterable by `?provider=`, cursor-paginated via `limit` and `cursor`). `GET /v1/accounts/{account}` returns `200 OK` with `Account` or `404 not_found`. Sealed credentials are never exposed.
- `[PROV-005]` `PATCH /v1/accounts/{account}` updates `name`, `apiKey`, `baseUrl` (explicit `null` clears `baseUrl` back to the provider's default endpoint), and/or `default: true`, returning `200 OK` with `Account`. Any change to `apiKey` or `baseUrl` re-verifies credentials against the provider before persisting. Duplicate names return `409 name_taken`, unknown accounts return `404 not_found`, and invalid `baseUrl` returns `400 invalid_request`.
- `[PROV-006]` `DELETE /v1/accounts/{account}` removes the account, promotes the next default if needed, notifies the provider via `End()` for sign-in accounts, and returns `204 No Content` (`404 not_found` if absent). Deletion fails with `409 conflict` while any non-archived actor explicitly references the account.

## 3. Unified Sign-Ins

- `[PROV-007]` `POST /v1/sign-ins` starts a pending interactive sign-in for a `sign_in` provider (`{ provider, name, default? }`) or re-authenticates an existing account (`{ account }`), returning `201 Created` with `SignIn` (`id`, `provider`, `flow`, `url`, `userCode`, `account`, `expiresAt`). `GET /v1/sign-ins/{signIn}` reads the pending sign-in (`200 SignIn`). `POST /v1/sign-ins/{signIn}/complete` submits flow credentials (`{ url }`, `{ code }`, or `{}`), seals the returned credential, creates or updates the account (clearing `signIn.signedOut` on re-auth), and returns `200 OK` with `Account`. `DELETE /v1/sign-ins/{signIn}` cancels the pending sign-in, calls `Abandon()` on the provider, and returns `204 No Content`.
- `[PROV-008]` Sign-in expiration & recoverable retry: expired pending sign-ins are cleaned up (calling `Abandon()`) and rejected with `404 not_found`. When a provider rejects `complete` with a recoverable error (e.g. typoed code), the sign-in remains pending so the caller can retry without restarting.

## 4. Authorization

- `[PROV-009]` All `/v1/accounts` and `/v1/sign-ins` endpoints require an authenticated `owner` session or an `engine` API key with `accounts:manage` permission. `agent` keys, `actor` keys, and `engine` keys without `accounts:manage` receive `403 forbidden`.

## 5. Internal Provider Runtime Contract

- `[PROV-010]` Every provider implements `core.ModelProvider`: uniform `Generate` returning provider-native `AssistantMessage`, normalized `Usage` & `Cost` (`reported` / `estimated` / `null`), abstract `Reasoning` (`low | medium | high | xhigh | max`) mapping, and normalized `ProviderError` failure classification (`auth`, `rate_limit`, `overloaded`, `context_length`, `invalid_request`, `network`, `other` with `Retryable` and optional `RetryAfterMs`).
- `[PROV-011]` Cross-provider history projection: every provider implements `Read(message)` (extracts normalized text, reasoning, tool calls), `Encode(view, model)` (converts foreign assistant turns without reasoning into native wire items), and `WithoutReasoning(message)` (strips reasoning blocks while preserving text and tool calls).
- `[PROV-012]` Built-in `anthropic` (Messages API, `compaction: "older"`, `webSearch: true`, `customBaseUrl: true`) and `openai` (Responses API, `compaction: "all"`, `webSearch: true`, `customBaseUrl: true`) wire adapters verify credentials, serialize requests/tool calls/reasoning parameters, parse usage and responses, and classify HTTP error responses accurately.
