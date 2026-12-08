# ChatGPT

A ChatGPT plan, signed in to in a browser, calling OpenAI's Responses API with the plan's access
token. Its models are OpenAI's, at OpenAI's prices.

| Property          | Value                                  |
| ----------------- | -------------------------------------- |
| format            | `openai-responses`                     |
| callIds           | `^[A-Za-z0-9_-]{1,64}$`                |
| chargedPerToken   | no                                     |
| needsSQLite       | yes                                    |
| renewBefore       | 60,000                                 |
| compaction        | `all`                                  |

## Requests

### Calls are OpenAI's, with fewer fields

A call is streamed and `store: false`. It sends no `max_output_tokens`, `metadata` or
`temperature`. Reasoning and instructions are sent as for [OpenAI](openai.md).

### A level does not change in place

A plan's calls do not take a `configuration_update`. A new level is sent with the next call.
Tools are not changed in place either: each call is sent with the tools offered now.

### Compaction is asked for with a threshold

A compaction call sends `context_management: [{type: "compaction", compact_threshold: 1000}]`.
Any conversation is longer than that, so the server compacts it. A plan's calls do not take a
`compaction_trigger` item.

### A token is renewed before it ends

An access token that ends within a minute is renewed before the call. A renewal that is refused
signs the account out.

## Cache

As [OpenAI](openai.md#cache), with nothing charged by the token.

### A call cannot ask how long its cache is kept

ChatGPT is not sent `prompt_cache_options`. A call that names a retention is `invalid_request`,
and nothing is sent.

## Failures

As for [OpenAI](openai.md), and:

| ChatGPT says                       | The engine's failure | Tried again |
| ---------------------------------- | -------------------- | ----------- |
| `subscription_sharing_*`           | `auth` or `rate_limit` | no        |
| `chatpass_v2_*`                    | `auth` or `rate_limit` | no        |
| 429 `usage_limit_reached`          | `rate_limit`, with when it resets | no |
| 429 `usage_not_included`           | `rate_limit`         | no          |

### A used-up plan is not tried again before it resets

A plan whose limit is used up answers 429 `usage_limit_reached`, with `resets_at` in Unix
seconds. The failure is not tried again, and its message says when the limit resets, in UTC.

## Differs from the docs

- **No public source for the sign-in.** The flow we use has no public documentation:
  `dynamic_agent_client`, the scope `chatgpt.tokens.use.direct`, calls to `api.openai.com`, and
  the `subscription_sharing_*` codes. The flow that Codex uses is public. It signs in as the client
  `app_EMoamEEZ73f0CkXaXp7hrann` and calls `chatgpt.com/backend-api/codex`, with the headers
  `chatgpt-account-id`, `originator` and `x-codex-turn-state`.
- **The plan's usage is not read.** The `x-codex-primary-*` and `x-codex-secondary-*` headers,
  and the `codex.rate_limits` event, say how much of the plan is used and when it resets. We
  ignore them.

## Checked with real calls

On 2026-12-09, with Codex's sign-in, on a plan whose weekly limit was used up:

- Every model answers 429 with `{"type": "usage_limit_reached", "plan_type", "resets_at",
  "limit_window_minutes", "resets_in_seconds"}`.
- Every answer carries `x-codex-primary-used-percent`, `x-codex-primary-reset-at` and the like.
- A call that is not streamed is refused: "Stream must be set to true".
- Codex's token is refused by `api.openai.com`, for want of the `api.responses.write` scope. Our
  flow needs its own sign-in.

Nothing else could be called until the limit resets, on 2026-12-12 at 23:43.
