---
title: API Overview
description: Base URL, authentication, ID prefixes, pagination, error envelope, and health endpoints for the Acentric HTTP API.
---

# API Overview

All runtime endpoints are served over HTTP as JSON under `/v1`.

## Authentication

Pass either an API key or an owner session cookie:

| Mechanism | Header / Cookie | Notes |
| --- | --- | --- |
| **API Key** | `Authorization: Bearer ac_...` | Scoped to `engine`, `agent`, or `actor` with granular permissions. |
| **Owner Session** | `Cookie: acentric_session=...` | Full access. State-changing cookie requests require a matching `Origin` header (CSRF protection). |

## Conventions

- **Content-Type:** `application/json` with a `51 MiB` limit for actor inputs and `25 MiB` for other JSON bodies. Machine file upload chunks allow `8 MiB`.
- **Timestamps & durations:** Unix milliseconds (`int64`, e.g. `createdAt`, `expiresAt`, `everyMs`, `durationMs`) unless a parameter explicitly specifies seconds (e.g. `wait`, `timeout`, `idleTimeoutSeconds`).
- **Unknown JSON fields:** Rejected with `400 invalid_request`.
- **Request ID:** Every response includes `X-Request-Id`, matching `error.requestId` on failures.
- **Name or ID addressing:** Routes taking `{agent}`, `{machine}`, `{account}` (sandbox), or `{template}` accept either the resource ID or its unique name.

## ID Prefixes

| Prefix | Resource | Prefix | Resource |
| --- | --- | --- | --- |
| `agt_` | Agent | `mch_` | Machine / Sandbox |
| `dep_` | Deployment | `sba_` | Sandbox account |
| `act_` | Actor | `tpl_` | Sandbox template |
| `inp_` | Actor input | `key_` | API key |
| `cmp_` | Compaction | `ses_` | Owner session |
| `acc_` | Model account | `sin_` | Plan sign-in |
| `aud_` | Audit event | `usg_` | Usage call record |

## Pagination

Paginated list endpoints accept `?limit=<n>` (default `50`) and `?cursor=<token>`, returning:

```json
{
  "items": [],
  "nextCursor": "string | null"
}
```

Pass `nextCursor` as `?cursor=` until `nextCursor` is `null`.

## Error Envelope

All non-2xx responses return:

```json
{
  "error": {
    "code": "not_found",
    "message": "actor not found",
    "details": {},
    "requestId": "req_..."
  }
}
```

### Error Codes

| HTTP Status | `error.code` | Meaning |
| --- | --- | --- |
| `400` | `invalid_request` | Malformed JSON, unknown field, or invalid parameter. |
| `400` | `invalid_agent` | Agent bundle failed structural validation. |
| `400` | `invalid_configuration` | Actor configuration failed the agent's schema. |
| `400` | `invalid_input` | Input payload failed schema validation or handler errored. |
| `400` | `unknown_input` | Input `type` is not declared by the actor's deployment. |
| `400` | `unsupported_protocol` | Unsupported `manifest.protocol` version. |
| `400` | `unsupported_feature` | Requested feature is not supported in this configuration. |
| `401` | `unauthorized` | Missing, invalid, or expired session, API key, or enrolment token. |
| `403` | `forbidden` | Caller lacks the required scope or permission. |
| `403` | `machine_refused` | Machine daemon refused the requested file operation. |
| `404` | `not_found` | Resource does not exist (or provider is disabled). |
| `409` | `conflict` | State conflict (e.g. deleting an active agent/account or retrying a non-failed turn). |
| `409` | `name_taken` | Resource name is already in use. |
| `409` | `actor_busy` | Operation requires `status: "idle"`, but actor is `working`. |
| `409` | `actor_archived` | Operation is not permitted on an `archived` actor. |
| `409` | `machine_offline` | Connected machine is offline or sandbox cannot be started. |
| `413` | `too_large` | Request body exceeds size limit. |
| `422` | `provider_failed` | Model provider rejected the key, sign-in, or request. |
| `429` | `rate_limited` | Rate limit exceeded (`Retry-After` header in seconds). |
| `502` | `sandbox_provider_failed` | Sandbox provider API call failed. |
| `503` | `unavailable` | Required dependency/provider/search backend is unavailable or server is upgrading. |
| `500` | `internal_error` | Unexpected server error. |

---

## Health & Probes

### `GET /v1/health`

Returns server status, version, and release channel. **Auth:** None.

**Response `200`**

```json
{
  "ok": true,
  "version": "0.0.1",
  "channel": "stable"
}
```

### `GET /health`

Readiness probe. Returns `503` with `problems` while upgrading or unable to serve traffic. **Auth:** None.

**Response `200` / `503`**

```json
{
  "ok": true,
  "version": "0.0.1",
  "problems": []
}
```

### `GET /health/live`

Liveness probe. Returns `200` whenever the process is alive (including during startup migrations). **Auth:** None.

**Response `200`**

```json
{
  "ok": true,
  "version": "0.0.1"
}
```
