# Fireworks

Fireworks' Responses API at `https://api.fireworks.ai/inference/v1`, called with an API key.

## Values

Written from the adapter's description by `go run ./tools/providers`; see [Types](types.md#inside-the-engine).

<!-- values -->
| Provider | Value |
| --- | --- |
| `id` | `fireworks` |
| `auth` | `api_key`, `customBaseUrl` |
| `plan` | no |
| `webSearch` | no |
| `format` | `fireworks-responses` |
| `callIDs` | `^[A-Za-z0-9_-]{1,64}$` |
| `needsSQLite` | no |
| `renewBefore` | — |
| `signedOutOnAuthFailure` | no |
| `compaction.mode` | `summary` |
| `compaction.readable` | no |
| `compaction.keptAtTurnChange` | no |
| `cache.marked` | no |
| `cache.chosen` | no |

| Model | Name | `contextWindow` | Reads | `maxOutput` | `input` | `levels`: low, medium, high, xhigh, max |
| --- | --- | --- | --- | --- | --- | --- |
| `accounts/fireworks/models/kimi-k3p1-pro` | Kimi K3.1 Pro | 1,048,576 | 1,048,576 | not said | text, image | low, high, high, max, max |
| `accounts/fireworks/models/deepseek-v4p1-flash-1017` | DeepSeek V4.1 Flash 1017 | 1,048,576 | 1,048,576 | not said | text, image | low, high, high, high, max |
| `accounts/fireworks/models/glm-5p3-flash` | GLM 5.3 Flash | 1,048,576 | 1,048,576 | not said | text, image | low, high, high, max, max |
| `accounts/fireworks/models/glm-5p3` | GLM 5.3 | 1,048,576 | 1,048,576 | not said | text | low, high, high, max, max |

| Model | `kept` | `boundTo` | `onMismatch` | `readableFrom` | `levelInPlace` | `toolsInPlace` |
| --- | --- | --- | --- | --- | --- | --- |
| `accounts/fireworks/models/kimi-k3p1-pro` | yes | nothing | — | any | no | no |
| `accounts/fireworks/models/deepseek-v4p1-flash-1017` | yes | nothing | — | any | no | no |
| `accounts/fireworks/models/glm-5p3-flash` | yes | nothing | — | any | no | no |
| `accounts/fireworks/models/glm-5p3` | yes | nothing | — | any | no | no |

| Model | Prompt | `input` | `output` | `cacheRead` | `cacheWrites` |
| --- | --- | --- | --- | --- | --- |
| `accounts/fireworks/models/kimi-k3p1-pro` | any | $2 | $10 | $0.2 | — |
| `accounts/fireworks/models/deepseek-v4p1-flash-1017` | any | $0.3 | $1.2 | $0.006 | — |
| `accounts/fireworks/models/glm-5p3-flash` | any | $0.15 | $0.5 | $0.03 | — |
| `accounts/fireworks/models/glm-5p3` | any | $1.4 | $4.4 | $0.26 | — |
<!-- /values -->

## Requests

### Reasoning is plain text

Reasoning comes back as text, in the `content` of a `reasoning` item, with no signature, and is
bound to nothing. It is read from there, and sent back as it came. The engine never drops it,
except after a switch of provider.

### A call is not stored

Every call says `store: false`. Fireworks would otherwise keep each call and its answer for up to
30 days, and the engine sends the whole conversation each time, so nothing stored would be read.

### Levels collapse to what each model has

Each model has fewer levels than the engine. Each of the engine's is sent as the nearest the
model has.

### Fireworks does not compact

The engine compacts by asking the model for a written summary.

### Calls to one actor go to one cache

`prompt_cache_key` is the actor's ID, so its calls reuse one prompt cache.

## Cache

Fireworks caches on its own, with no mark and no time to ask for. An entry is kept from several
minutes to several hours, as busy as it is, oldest out first. Writing to the cache costs no
more than input; a token read from it costs the model's `cacheRead`.

| Retention | Asked for as | Kept for                      | Write |
| --------- | ------------ | ----------------------------- | ----- |
| (one)     | nothing      | several minutes to some hours | 1×    |

Usage says how many tokens were read from the cache, in `cached_tokens`, and nothing of writes.

### A call cannot ask how long its cache is kept

A call that names a retention is `invalid_request`, and nothing is sent.

## Failures

| Fireworks says                                        | The engine's failure | Tried again |
| ----------------------------------------------------- | -------------------- | ----------- |
| `maximum context length`, `prompt is too long`       | `context_length`     | after compacting |
| 429, 500, 502, 503, 504                               | `rate_limit`, `overloaded`, `other` | yes |
| 402                                                   | `rate_limit`         | no          |
| 401, 403, 412                                         | `auth`               | no          |

## Checked with real calls

On 2026-12-09:

- `usage` has OpenAI's names: `input_tokens`, `input_tokens_details.cached_tokens`,
  `output_tokens`, `output_tokens_details.reasoning_tokens`.
- Every model takes `low`, `medium`, `high`, `xhigh` and `max`. Kimi and DeepSeek take `none`;
  GLM 5.3 and GLM 5.3 Flash refuse it, as models that always think.
- Reasoning sent back is read into the prompt by all four: the input grows by it. In a tool loop,
  Kimi K3.1 recalls what only its reasoning held.
- Tool call IDs look like `call_<hex>` and `chatcmpl-tool-<hex>`.
- GLM 5.3 refuses an image: 400 "Invalid image or video input". The other three take one.
- A file is dropped without a word by every model.
- The window is 1,048,576 tokens.
- `store: false` is taken.
- A call that starts as the one before reads it from the cache: usage says so in
  `cached_tokens`, and says nothing of writes.
