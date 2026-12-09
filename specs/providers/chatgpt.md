# ChatGPT

A ChatGPT plan, signed in to in a browser, calling OpenAI's Responses API with the plan's access
token. Its models are OpenAI's, at OpenAI's prices.

## Values

Written from the adapter's description by `go run ./tools/providers`; see [Types](types.md#inside-the-engine).

<!-- values -->
| Provider | Value |
| --- | --- |
| `id` | `chatgpt` |
| `auth` | `sign_in`, `callback_url` |
| `plan` | yes |
| `webSearch` | yes |
| `format` | `openai-responses` |
| `callIDs` | `^[A-Za-z0-9_-]{1,64}$` |
| `needsSQLite` | yes |
| `renewBefore` | 1m0s |
| `signedOutOnAuthFailure` | no |
| `compaction.mode` | `all` |
| `compaction.readable` | no |
| `compaction.keptAtTurnChange` | no |
| `cache.marked` | no |
| `cache.chosen` | no |

| Model | Name | `contextWindow` | Reads | `maxOutput` | `input` | `levels`: low, medium, high, xhigh, max |
| --- | --- | --- | --- | --- | --- | --- |
| `gpt-6.2-astra` | GPT-6.2 Astra | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6.2-sol` | GPT-6.2 Sol | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6.1-terra` | GPT-6.1 Terra | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6-luna` | GPT-6 Luna | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |

| Model | `kept` | `boundTo` | `onMismatch` | `readableFrom` | `levelInPlace` | `toolsInPlace` |
| --- | --- | --- | --- | --- | --- | --- |
| `gpt-6.2-astra` | yes | instructions, tools, webSearch, account | dropped | `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-luna` | no | no |
| `gpt-6.2-sol` | yes | instructions, tools, webSearch, account | dropped | `gpt-6.2-sol`, `gpt-6-luna` | no | no |
| `gpt-6.1-terra` | yes | nothing | — | `gpt-6.1-terra`, `gpt-6-luna` | no | no |
| `gpt-6-luna` | yes | nothing | — | `gpt-6-luna` | no | no |

| Model | Prompt | `input` | `output` | `cacheRead` | `cacheWrites` |
| --- | --- | --- | --- | --- | --- |
| `gpt-6.2-astra` | up to 272,000 | $8 | $40 | $0.4 | `30m` $10, `12h` $20 |
| `gpt-6.2-astra` | over 272,000 | $16 | $60 | $0.8 | `30m` $20, `12h` $40 |
| `gpt-6.2-sol` | up to 272,000 | $2 | $10 | $0.1 | `30m` $2.5, `12h` $5 |
| `gpt-6.2-sol` | over 272,000 | $4 | $15 | $0.2 | `30m` $5, `12h` $10 |
| `gpt-6.1-terra` | up to 272,000 | $1 | $5 | $0.05 | `30m` $1.25, `12h` $2.5 |
| `gpt-6.1-terra` | over 272,000 | $2 | $7.5 | $0.1 | `30m` $2.5, `12h` $5 |
| `gpt-6-luna` | up to 272,000 | $0.1 | $0.5 | $0.01 | `30m` $0.125, `12h` $0.25 |
| `gpt-6-luna` | over 272,000 | $0.2 | $0.75 | $0.02 | `30m` $0.25, `12h` $0.5 |

| Models | `multipliers` |
| --- | --- |
| `gpt-6.2-astra`, `gpt-6.2-sol` | `service_tier` `default` 1×; `service_tier` `priority` 2×; `service_tier` `fast` 2×; `service_tier` `ultrafast` 3×; `service_tier` `ultrafast` 6× from 2027-03-01 08:00 UTC |
| `gpt-6.1-terra`, `gpt-6-luna` | `service_tier` `default` 1×; `service_tier` `priority` 2×; `service_tier` `fast` 2×; `service_tier` `flex` 0.5× |
<!-- /values -->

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
