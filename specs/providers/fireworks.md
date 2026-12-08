# Fireworks

Fireworks' Responses API at `https://api.fireworks.ai/inference/v1`, called with an API key.

| Property          | Value                                  |
| ----------------- | -------------------------------------- |
| format            | `fireworks-responses`                  |
| callIds           | `^[A-Za-z0-9_-]{1,64}$`                |
| chargedPerToken   | yes                                    |
| needsSQLite       | no                                     |
| compaction        | `summary`                              |

## Models

| Model                                              | Takes          |
| -------------------------------------------------- | -------------- |
| `accounts/fireworks/models/kimi-k3p1-pro`          | text, images   |
| `accounts/fireworks/models/deepseek-v4p1-flash-1017` | text, images |
| `accounts/fireworks/models/glm-5p3-flash`          | text, images   |
| `accounts/fireworks/models/glm-5p3`                | text           |

Each reads 1,048,576 tokens. None is dearer above a size. None takes files.

## Requests

### Reasoning is plain text

Reasoning comes back as text, in the `content` of a `reasoning` item, with no signature, and is
bound to nothing. It is read from there, and sent back as it came. The engine never drops it,
except after a switch of provider.

### A call is not stored

Every call says `store: false`. Fireworks would otherwise keep each call and its answer for up to
30 days, and the engine sends the whole conversation each time, so nothing stored would be read.

### Levels collapse to what each model has

DeepSeek V4.1 has low, high and max. Kimi K3 and GLM have fewer. The engine's levels are sent as
the nearest that each model has (see [Reasoning](reasoning.md#levels)).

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
