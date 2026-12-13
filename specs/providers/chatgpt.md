# ChatGPT

A ChatGPT plan, signed in to in a browser, calling OpenAI's Responses API with the plan's access
token. Its catalog lists the models Acentric supports at OpenAI's prices. The
[models available to a signed-in account](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference)
depend on its plan and workspace. Acentric sends the selected ID without falling back to another model.

- [CGP-001] Before initial registration, store a UUIDv4 URN in the server data directory.
  Reuse this host ID on restart and reauthorization. Each attempt gets fresh state, nonce
  and PKCE challenge. See [host identity](https://developers.openai.com/siwc/token-sharing-open-source).
- [CGP-002] Read completed SSE streams even when the Content-Type header is absent.
  Accept JSON responses and errors as before. A truncated stream cannot complete a turn.
- [CGP-003] Replay encrypted reasoning only for the same model. Preserve visible history,
  tool calls and results on model changes. Send current functions in a developer
  `additional_tools` input item and hosted web search in top-level `tools`.
- [CGP-004] For account-specific discovery, fetch the selected account's live models with
  its current access token. Keep listed and supported models in server order, using their
  display names. Never add retired models or change the shared catalog.
- [CGP-005] When deleting a ChatGPT account, retry transient revocation failures with
  bounded backoff. Report an unconfirmed remote revocation even after local deletion.

## Values

Written from the adapter's object by `go run ./tools/providers`; see [Types](types.md#a-provider).

<!-- values -->
| Provider | Value |
| --- | --- |
| `id` | `chatgpt` |
| `auth` | `sign_in`, `callback_url` |
| `plan` | yes |
| `webSearch` | yes |
| `format` | `openai-responses` |
| `renewBefore` | 1m0s |
| `signedOutOnAuthFailure` | no |
| `compaction.mode` | `all` |
| `compaction.readable` | no |
| `compaction.keptAtTurnChange` | no |
| `cache.marked` | no |
| `cache.chosen` | no |

| Model | Name | `contextWindow` | Reads | `maxOutput` | `input` | `levels`: low, medium, high, xhigh, max |
| --- | --- | --- | --- | --- | --- | --- |
| `gpt-6.3-astra` | GPT-6.3 Astra | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6.2-sol` | GPT-6.2 Sol | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6.1-terra` | GPT-6.1 Terra | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6-luna` | GPT-6 Luna | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |

| Model | `kept` | `boundTo` | `onMismatch` | `readableFrom` | `levelInPlace` | `toolsInPlace` |
| --- | --- | --- | --- | --- | --- | --- |
| `gpt-6.3-astra` | yes | instructions, tools, webSearch, account | dropped | `gpt-6.3-astra` | no | no |
| `gpt-6.2-sol` | yes | instructions, tools, webSearch, account | dropped | `gpt-6.2-sol` | no | no |
| `gpt-6.1-terra` | yes | nothing | — | `gpt-6.1-terra` | no | no |
| `gpt-6-luna` | yes | nothing | — | `gpt-6-luna` | no | no |

| Model | Prompt | `input` | `output` | `cacheRead` | `cacheWrites` |
| --- | --- | --- | --- | --- | --- |
| `gpt-6.3-astra` | up to 272,000 | $8 | $40 | $0.4 | `30m` $10, `12h` $20 |
| `gpt-6.3-astra` | over 272,000 | $16 | $60 | $0.8 | `30m` $20, `12h` $40 |
| `gpt-6.2-sol` | up to 272,000 | $2 | $10 | $0.1 | `30m` $2.5, `12h` $5 |
| `gpt-6.2-sol` | over 272,000 | $4 | $15 | $0.2 | `30m` $5, `12h` $10 |
| `gpt-6.1-terra` | up to 272,000 | $1 | $5 | $0.05 | `30m` $1.25, `12h` $2.5 |
| `gpt-6.1-terra` | over 272,000 | $2 | $7.5 | $0.1 | `30m` $2.5, `12h` $5 |
| `gpt-6-luna` | up to 272,000 | $0.1 | $0.5 | $0.01 | `30m` $0.125, `12h` $0.25 |
| `gpt-6-luna` | over 272,000 | $0.2 | $0.75 | $0.02 | `30m` $0.25, `12h` $0.5 |

| Models | `multipliers` |
| --- | --- |
| `gpt-6.3-astra` | `service_tier` `default` 1×; `service_tier` `priority` 2×; `service_tier` `fast` 2× |
| `gpt-6.2-sol` | `service_tier` `default` 1×; `service_tier` `priority` 2×; `service_tier` `fast` 2×; `service_tier` `ultrafast` 3×; `service_tier` `ultrafast` 6× from 2027-03-01 08:00 UTC |
| `gpt-6.1-terra`, `gpt-6-luna` | `service_tier` `default` 1×; `service_tier` `priority` 2×; `service_tier` `fast` 2×; `service_tier` `flex` 0.5× |
<!-- /values -->

## Requests

### Calls are OpenAI's, with fewer fields

The [plan preview](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)
requires `stream: true`, `store: false` and the conversation in `input`. A call sends no
`max_output_tokens`, `metadata` or `temperature`. Reasoning and instructions are sent as for
[OpenAI](openai.md). The plan accepts text, images and documents on GPT-6.3 Astra. It does
not accept audio or video.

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
| `subscription_sharing_unsupported_capability`, `subscription_sharing_route_not_supported` | `invalid_request` | no |
| `subscription_sharing_usage_unavailable`, `subscription_sharing_user_unavailable` | `overloaded` | yes |
| `subscription_sharing_user_not_eligible`, `subscription_sharing_usage_limit_exceeded` | `rate_limit` | no |
| `subscription_sharing_invalid_user` | `auth` | no |
| `chatpass_v2_*`                    | `auth` or `rate_limit` | no        |
| 429 `usage_limit_reached`          | `rate_limit`, with when it resets | no |
| 429 `usage_not_included`           | `rate_limit`         | no          |

### A used-up plan is not tried again before it resets

A plan whose limit is used up answers 429 `usage_limit_reached`, with `resets_at` in Unix
seconds. The failure is not tried again, and its message says when the limit resets, in UTC.

## Checked with real calls

On 2026-12-13, with a ChatGPT plan, all four models returned completed SSE streams
without a Content-Type header. Same-model replay worked for all four. All twelve
cross-model replays reported `model_mismatch` in `input_transformations`.
