# Anthropic

The Messages API at `https://api.anthropic.com`, called with an API key.

| Property          | Value                                  |
| ----------------- | -------------------------------------- |
| format            | `anthropic-messages`                   |
| callIds           | `^[A-Za-z0-9_-]{1,64}$`                |
| chargedPerToken   | yes                                    |
| needsSQLite       | no                                     |
| compaction        | `older`, summary readable, kept part starts at a turn change |

## Models

| Model               | Default level | After a change | Account-bound | Dearer above |
| ------------------- | ------------- | -------------- | ------------- | ------------ |
| `claude-fable-5-2`  | high          | dropped        | yes           |              |
| `claude-opus-5-5`   | medium        | dropped        | to check      |              |
| `claude-sonnet-5-5` | high          | dropped        | yes           |              |
| `claude-haiku-5-5`  | medium        | dropped        | yes           | 100,000      |

Each reads 1,000,000 tokens and writes up to 128,000. Each takes text, images and files. Each
model's price is multiplied by how its answer says it was served: `service_tier` `standard` 1×
and `batch` 0.5×, `inference_geo` `global` 1× and `us` 1.1×, `speed` `standard` 1× and `fast` 2×.
Another value has no published price, and the call no cost.

## Requests

### Reasoning is always on, summarised

Every call sends `thinking: {type: "adaptive", display: "summarized"}`, with the level as
`output_config.effort`. These models reject a thinking budget, turning thinking off, and
`temperature`, `top_p` and `top_k`. They also reject a forced tool choice and an answer that
starts with a prefill. None of these is sent.

### Thinking tied to a change is dropped

Every call sends `thinking.block_binding.prefix_mismatch_behavior: "drop_block"`, with the beta
`thinking-binding-controls-2026-08-01`. Thinking whose instructions, tools or earlier messages
have changed since is then dropped by Anthropic, without a failure. Without it, Fable 5.2 refuses
the call, and the others read the thinking as if nothing changed. The engine's mark still keeps
such thinking from being sent.

### An answer is sent back exactly as it came

Thinking blocks, including empty and redacted ones, web search results and compaction blocks go
back byte for byte. Each block's signature covers the instructions, the tools and every earlier
message. An edit anywhere before a block makes the block no good.

### A level changes in place

A level change is a `role: "system"` message with no text and `output_config.effort`, sent with
the beta `mid-conversation-output-config-2026-07-01`.

### Web search is Anthropic's own

The tool `web_search_20260318` with `allowed_callers: ["direct"]`, at $10 per 1,000 searches.
Turning it on or off changes the tools, so it is a change that reasoning is bound to.

### Compaction is asked for with the conversation as it was sent

A compaction call sends `compaction: {type: "summarize"}` with the beta `compact-2026-09-04`. It
sends the same model, instructions, tools and thinking as the actor's calls. Every later call
that starts with the block names the beta too. Only the newest block is sent.

## Cache

A call marks where what is cached ends with `cache_control`. A read keeps the entry for its
time again.

| Retention | Asked for as                                | Kept for   | Write |
| --------- | ------------------------------------------- | ---------- | ----- |
| `5m`      | `{type: "ephemeral"}`                       | 5 minutes  | 1.25× |
| `1h`      | `{type: "ephemeral", ttl: "1h"}`            | 1 hour     | 2×    |

| Model               | Input  | Write, 5m | Write, 1h | Read  |
| ------------------- | ------ | --------- | --------- | ----- |
| `claude-fable-5-2`  | 8      | 10        | 16        | 0.2   |
| `claude-opus-5-5`   | 4      | 5         | 8         | 0.2   |
| `claude-sonnet-5-5` | 2      | 2.5       | 4         | 0.1   |
| `claude-haiku-5-5`  | 0.1    | 0.125     | 0.2       | 0.01  |
| Haiku, above 100,000 | 0.5   | 0.625     | 1         | 0.05  |

US dollars a million tokens, each model's `cacheWrites`. The engine marks the instructions and
the newest block it can, at `5m` unless the call asks for `1h`. A mark with the longer time has to come before one with the
shorter. Usage says how many tokens were written at each, in `cache_creation`
(`ephemeral_5m_input_tokens`, `ephemeral_1h_input_tokens`), and each is priced at its own.

### A call can ask for its cache to be kept an hour

A call that asks for `1h` puts `ttl: "1h"` on every mark it makes, so all of them are kept as
long. One that asks for `5m`, its model's first, or for none, marks as before. A retention its
model does not have is `invalid_request`, and nothing is sent.

## Failures

| Anthropic says                                       | The engine's failure | Tried again |
| ---------------------------------------------------- | -------------------- | ----------- |
| 400 `prompt is too long`, or 413                     | `context_length`     | after compacting |
| 400 `bound to a different conversation`, which `drop_block` keeps from happening | `stale_reasoning` | once, without the reasoning |
| 429, or 529                                          | `rate_limit`, `overloaded` | yes, after `retry-after` |
| 429 `enforced_spend_limit_reached`, 402, credit balance too low | `rate_limit` | no |
| 401, 403                                             | `auth`               | no          |
| `x-should-retry: false`                              | (as above)           | no          |

A refusal is an answer, not a failure. It costs nothing unless its category is `bio`,
`frontier_llm` or `reasoning_extraction`.

## Differs from the docs

- **Dropped reasoning is not reported.** `input_transformations` says which blocks Anthropic
  dropped, on a model or account switch. We never read it.
- **Tool results go one per message.** Each tool result is its own user message. The docs say a
  round's results go together in one.
- **Account states are invalid requests.** A Fable 5.2 call from an organisation without data
  retention, and a beta the organisation does not have, both come back as 400s. We treat them as
  invalid requests.

## Checked with real calls

On 2026-12-09:

- Fable 5.2 refuses with a 400 after a change of system prompt or tools, every time.
- Opus, Sonnet and Haiku 5.5 take the same call without a failure. With the binding beta, the
  answer says `thinking_mismatch_allowed`: the stale thinking was read.
- `drop_block` drops it on all four, and says `thinking_dropped`.
- After a switch, Fable 5.2 reads all four; Opus 5.5 reads Opus, Sonnet and Haiku; Sonnet 5.5
  reads Sonnet and Haiku; Haiku 5.5 reads only its own. Fable 5.2's thinking is read by no other.
- Two user messages in a row are joined into one.
- `usage.output_tokens_details.thinking_tokens` is sent, and counts what the output's thinking was.
- A compaction block is `{type, content, signature}`, with the summary as a string. The thinking
  of a kept turn after it stays good.

Whether Opus 5.5's thinking is bound to its account needs two organisations, which we do not
have.

On 2026-12-09, asking for `1h`:

- `ttl: "1h"` is taken with no beta. Usage puts the write in
  `cache_creation.ephemeral_1h_input_tokens`, and the engine prices it at 2×.
