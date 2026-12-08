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

Reasoning comes back as summary text, with no signature, and is bound to nothing. It is sent back
as it came. The engine never drops it, except after a switch of provider.

### Levels collapse to what each model has

DeepSeek V4.1 has low, high and max. Kimi K3 and GLM have fewer. The engine's levels are sent as
the nearest that each model has (see [Reasoning](reasoning.md#levels)).

### Fireworks does not compact

The engine compacts by asking the model for a written summary.

### Calls to one actor go to one cache

`prompt_cache_key` is the actor's ID, so its calls reuse one prompt cache.

## Failures

| Fireworks says                                        | The engine's failure | Tried again |
| ----------------------------------------------------- | -------------------- | ----------- |
| `prompt is too long`, `exceeds maximum context length` | `context_length`    | after compacting |
| 429, 500, 502, 503, 504                               | `rate_limit`, `overloaded`, `other` | yes |
| 402                                                   | `rate_limit`         | no          |
| 401, 403, 412                                         | `auth`               | no          |

## Differs from the docs

- **Answers are stored.** Fireworks keeps a call and its answer for up to 30 days unless the
  call says `store: false`. Zero data retention does not cover it. We never send `store: false`,
  though we never read anything back either.
- **Usage may be named otherwise.** We read `input_tokens`, `output_tokens` and their details,
  as OpenAI names them. Fireworks' reference says `prompt_tokens` and `completion_tokens`. If that
  is what it sends, every call costs nothing.
- **The window may be smaller.** Model pages say 1,040k, not 1,048,576.
- **GLM 5.3 takes no images.** The catalog says so, but the engine downgrades images by what the
  provider takes, not the model. GLM 5.3 is sent images.
- **Context errors are guessed.** Fireworks documents no message for a call that is too long.

## To check with a real call

- The names in `usage`.
- Whether a reasoning item sent back is read by the model.
- The levels GLM 5.3 and GLM 5.3 Flash take. The docs cover only GLM 5.2: high and max.
- What a call too long for its model says.
- Whether `reasoning.effort` takes `low` and `max` on the Responses API. The docs show only
  `high`.
