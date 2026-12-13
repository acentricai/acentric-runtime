---
title: Providers, Model Accounts & Sign-Ins
description: Endpoints for listing enabled model providers, managing API-key accounts, and running interactive subscription sign-in flows.
---

# Providers, Model Accounts & Sign-Ins

## Objects

### `Provider`

```json
{
  "id": "anthropic",
  "name": "Anthropic",
  "auth": { "type": "api_key", "customBaseUrl": true },
  "plan": false,
  "webSearch": true,
  "format": "anthropic-messages",
  "renewBefore": 0,
  "signedOutOnAuthFailure": false,
  "compaction": { "mode": "older", "readable": true, "keptAtTurnChange": true },
  "cache": { "marked": true, "chosen": true },
  "models": [
    {
      "id": "claude-sonnet-5-5",
      "name": "Claude Sonnet 5.5",
      "contextWindow": 1000000,
      "maxInput": 0,
      "maxOutput": 64000,
      "input": ["text", "image", "file"],
      "price": {
        "input": 3,
        "output": 15,
        "cacheRead": 0.3,
        "cacheWrites": [
          { "retention": "5m", "ttl": 300000, "price": 3.75 },
          { "retention": "1h", "ttl": 3600000, "price": 6 }
        ]
      },
      "levels": { "low": "low", "medium": "medium", "high": "high", "xhigh": "max", "max": "max" },
      "reasoning": {
        "kept": true,
        "boundTo": ["account"],
        "onMismatch": "refused",
        "readableFrom": null,
        "levelInPlace": true,
        "toolsInPlace": false
      }
    }
  ]
}
```

A model with `reasoning.persistent: true` accepts `reasoningMode: "persistent"`. Only OpenAI GPT-6.3 Astra advertises this capability.

### `Account`

```json
{
  "id": "acc_...",
  "provider": "anthropic",
  "name": "main",
  "credential": "api_key",
  "baseUrl": null,
  "signIn": null,
  "default": true,
  "actors": 3,
  "createdAt": 1765432100000
}
```

- `credential`: `"api_key"` | `"access_token"` | `"local_sign_in"`
- `signIn`: `null` for API-key accounts, or `{ "email": "user@example.com" | null, "signedOut"?: "reason" }` for plan accounts.

### `SignIn`

```json
{
  "id": "sin_...",
  "provider": "chatgpt",
  "flow": "callback_url",
  "url": "https://...",
  "userCode": null,
  "account": null,
  "expiresAt": 1765432700000
}
```

- `flow`: `"callback_url"` | `"code"` | `"device_code"`
- `account`: `null` for a new account, or `"acc_..."` when re-signing an existing account.

---

## Providers

### `GET /v1/providers`

Lists all providers currently enabled on the server (`chatgpt` and `claude` appear only when `ACENTRIC_CHATGPT=on` / `ACENTRIC_CLAUDE=on`). **Auth:** Any valid session or API key.

**Response `200`**

```json
{
  "items": [ /* Provider[] */ ]
}
```

**Errors:** `401 unauthorized`.

---

### `GET /v1/providers/{provider}`

Returns one enabled provider and its model catalog. Any signed-in user or API key can read the supported catalog.

For a ChatGPT model picker, call `GET /v1/providers/chatgpt?account=acc_...` as the owner or with `accounts:manage` each time you select an account. The server refreshes the access token when needed and returns the listed models Acentric supports, in the plan’s order. An empty list means no supported model is listed.

Account lookup can return `400 invalid_request`, `403 forbidden`, `404 not_found`, `422 provider_failed` or `503 unavailable`.

**Path Parameters:** `provider` (`anthropic` | `openai` | `fireworks` | `chatgpt` | `claude`)

**Response `200`** — `Provider`.

**Errors:** `401 unauthorized`, `404 not_found`.

---

## Model Accounts

### `POST /v1/accounts`

Adds an API-key model account. Validates the key live against the provider before storing it sealed. The first account for a provider automatically becomes its default. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `provider` | `string` | Yes | Provider ID (`auth.type === "api_key"`). |
| `name` | `string` | Yes | Unique account name across all accounts. |
| `apiKey` | `string` | Yes | Provider API key. |
| `baseUrl` | `string` | No | Custom HTTP(S) base URL (only if `provider.auth.customBaseUrl` is `true`). |
| `default` | `boolean` | No | Set `true` to make this the provider's default account. |

**Response `201`** — `Account`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 name_taken`, `422 provider_failed`, `503 unavailable`.

---

### `GET /v1/accounts`

Lists model accounts (newest first, cursor-paginated). Never returns keys or tokens. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Query Parameters**

| Param | Type | Description |
| --- | --- | --- |
| `provider` | `string` | Filter to one provider ID. |
| `limit` | `integer` | Page size (default `50`, max `200`). |
| `cursor` | `string` | Pagination cursor. |

**Response `200`**

```json
{
  "items": [ /* Account[] */ ],
  "nextCursor": null
}
```

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`.

---

### `GET /v1/accounts/{account}`

Reads one model account. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Path Parameters:** `account` (`acc_...`)

**Response `200`** — `Account`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `PATCH /v1/accounts/{account}`

Updates an account's name, API key, base URL, or default flag. Omitted fields are unchanged. Any new `apiKey` or `baseUrl` is verified live with the provider before applying changes. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Path Parameters:** `account` (`acc_...`)

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | `string` | No | New unique account name. |
| `apiKey` | `string` | No | New API key (API-key accounts only). |
| `baseUrl` | `string \| null` | No | New base URL, or `null` to reset to provider default (API-key accounts only). |
| `default` | `true` | No | Must be `true` to promote to default (`false` is rejected). |

**Response `200`** — `Account`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 name_taken`, `422 provider_failed`, `503 unavailable`.

---

### `DELETE /v1/accounts/{account}`

Deletes a model account (and signs out plan accounts). If the deleted account was default, the newest remaining account for that provider becomes default. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Path Parameters:** `account` (`acc_...`)

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`, `409 conflict` (referenced by a non-archived actor).

If the plan cannot confirm remote sign-out, the response is `422 provider_failed`. The local account has already been deleted. Disconnect the app in the provider’s settings.

---

## Plan Sign-Ins

### `POST /v1/sign-ins`

Starts an interactive sign-in for a new subscription plan account (`provider` + `name`) or re-signs an existing plan account (`account` only). **Auth:** Owner, or `engine` key with `accounts:manage`.

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `provider` | `string` | Conditional | Plan provider ID (`chatgpt` or `claude`). Required for a new account. |
| `name` | `string` | Conditional | Unique account name. Required for a new account. |
| `default` | `boolean` | No | Make the new account the provider's default. |
| `account` | `string` | Conditional | Existing account ID (`acc_...`) to re-sign in. Mutually exclusive with `provider`/`name`. |

**Response `201`** — `SignIn`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`.

---

### `GET /v1/sign-ins/{signIn}`

Reads a pending sign-in flow. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Path Parameters:** `signIn` (`sin_...`)

**Response `200`** — `SignIn`.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found` (unknown, completed, cancelled, or expired).

---

### `POST /v1/sign-ins/{signIn}/complete`

Completes a sign-in flow and creates (or updates) the plan account. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Path Parameters:** `signIn` (`sin_...`)

**Request Body**

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `url` | `string` | Conditional | Full callback redirect URL (for `flow: "callback_url"`, e.g. `chatgpt`). |
| `code` | `string` | Conditional | Authorization code shown after login (for `flow: "code"`, e.g. `claude`). |

**Response `200`** — `Account`.

**Errors:** `400 invalid_request`, `401 unauthorized`, `403 forbidden`, `404 not_found`, `422 provider_failed`, `503 unavailable`.

---

### `DELETE /v1/sign-ins/{signIn}`

Cancels a pending sign-in flow. **Auth:** Owner, or `engine` key with `accounts:manage`.

**Path Parameters:** `signIn` (`sin_...`)

**Response `204`** — Empty body.

**Errors:** `401 unauthorized`, `403 forbidden`, `404 not_found`.
