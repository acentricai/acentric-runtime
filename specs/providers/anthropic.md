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
| `claude-fable-5-2`  | high          | refused        | yes           |              |
| `claude-opus-5-5`   | medium        | stale          | to check      |              |
| `claude-sonnet-5-5` | high          | stale          | yes           |              |
| `claude-haiku-5-5`  | medium        | stale          | yes           | 100,000      |

Each reads 1,000,000 tokens and writes up to 128,000. Each takes text, images and files.

## Requests

### Reasoning is always on, summarised

Every call sends `thinking: {type: "adaptive", display: "summarized"}`, with the level as
`output_config.effort`. These models reject a thinking budget, turning thinking off, and
`temperature`, `top_p` and `top_k`. They also reject a forced tool choice and an answer that
starts with a prefill. None of these is sent.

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

## Failures

| Anthropic says                                       | The engine's failure | Tried again |
| ---------------------------------------------------- | -------------------- | ----------- |
| 400 `prompt is too long`, or 413                     | `context_length`     | after compacting |
| 400 `bound to a different conversation`              | `stale_reasoning`    | once, without the reasoning |
| 429, or 529                                          | `rate_limit`, `overloaded` | yes, after `retry-after` |
| 429 `enforced_spend_limit_reached`, 402, credit balance too low | `rate_limit` | no |
| 401, 403                                             | `auth`               | no          |
| `x-should-retry: false`                              | (as above)           | no          |

A refusal is an answer, not a failure. It costs nothing unless its category is `bio`,
`frontier_llm` or `reasoning_extraction`.

## Differs from the docs

- **No binding controls.** Anthropic lets a call choose what happens to reasoning after a change:
  `thinking.block_binding.prefix_mismatch_behavior: "drop_block"` drops it without a failure,
  with the beta `thinking-binding-controls-2026-08-01`. We do not send it. On Opus, Sonnet and
  Haiku 5.5, reasoning sent after a change may then be read as if nothing changed, and billed.
  The engine's mark is what keeps that from happening.
- **Dropped reasoning is not reported.** `input_transformations` says which blocks Anthropic
  dropped, on a model or account switch. We never read it.
- **Tool results go one per message.** Each tool result is its own user message. The docs say a
  round's results go together in one.
- **`thinking_tokens` is not in the docs.** We read
  `usage.output_tokens_details.thinking_tokens`. The output count already includes thinking.
- **Account states are invalid requests.** A Fable 5.2 call from an organisation without data
  retention, and a beta the organisation does not have, both come back as 400s. We treat them as
  invalid requests.

## To check with a real call

- Whether Opus 5.5's reasoning is bound to its account.
- Whether consecutive user messages are joined, or refused.
- The size of `thinking_tokens`, if it exists.
