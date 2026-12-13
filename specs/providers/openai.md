# OpenAI

The Responses API at `https://api.openai.com/v1`, called with an API key. Nothing is stored at
OpenAI: every call is `store: false` and sends the whole conversation.

## Values

Written from the adapter's object by `go run ./tools/providers`; see [Types](types.md#a-provider).

<!-- values -->
| Provider | Value |
| --- | --- |
| `id` | `openai` |
| `auth` | `api_key`, `customBaseUrl` |
| `plan` | no |
| `webSearch` | yes |
| `format` | `openai-responses` |
| `renewBefore` | — |
| `signedOutOnAuthFailure` | no |
| `compaction.mode` | `all` |
| `compaction.readable` | no |
| `compaction.keptAtTurnChange` | no |
| `cache.marked` | no |
| `cache.chosen` | yes |

| Model | Name | `contextWindow` | Reads | `maxOutput` | `input` | `levels`: low, medium, high, xhigh, max |
| --- | --- | --- | --- | --- | --- | --- |
| `gpt-6.3-astra` | GPT-6.3 Astra | 1,050,000 | 922,000 | 128,000 | text, image, file, audio, video | low, medium, high, xhigh, max |
| `gpt-6.2-sol` | GPT-6.2 Sol | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6.1-terra` | GPT-6.1 Terra | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |
| `gpt-6-luna` | GPT-6 Luna | 1,050,000 | 922,000 | 128,000 | text, image, file | low, medium, high, xhigh, max |

| Model | `kept` | `boundTo` | `onMismatch` | `readableFrom` | `levelInPlace` | `toolsInPlace` |
| --- | --- | --- | --- | --- | --- | --- |
| `gpt-6.3-astra` | yes | instructions, tools, webSearch, account | dropped | `gpt-6.3-astra` | yes | yes |
| `gpt-6.2-sol` | yes | instructions, tools, webSearch, account | dropped | `gpt-6.2-sol` | yes | yes |
| `gpt-6.1-terra` | yes | nothing | — | `gpt-6.1-terra` | yes | yes |
| `gpt-6-luna` | yes | nothing | — | `gpt-6-luna` | yes | yes |

`gpt-6.3-astra` supports `reasoning.persistent`.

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

[GPT-6.3 Astra](https://developers.openai.com/api/docs/models/gpt-6.3-astra) replaces GPT-6.2 Astra
on both OpenAI and ChatGPT. The old ID is rejected on actor creation, model changes and
`spawn_agent` ([ACT-004](../actors.md)). There is no alias.

Astra and Sol bind reasoning to the instructions, tools, web search and account. Terra and Luna
bind it to none of these. Each model reads up to 922,000 tokens of its 1,050,000-token window.

## Requests

### Audio input on GPT-6.3 Astra

Only Astra on an API key takes [recordings](https://developers.openai.com/api/docs/guides/audio-understanding).
Each becomes an `input_audio` part with a base64 data URL in `audio_url`. Raw PCM also sends
`format: {type: "audio/pcm", sample_rate}`. No upload or remote audio URL is used.

[Responses](https://developers.openai.com/api/reference/resources/responses/methods/create)
takes audio only in user messages. A tool result keeps its call ID and a text marker for each
recording. The recordings follow the group of tool results in user content labeled by call ID,
in result order and marked as untrusted data. Replaying the conversation uses the same order.

A complete data URL may be at most 50 MiB. A clip may run for 20 minutes and a request may
carry 64 MiB of decoded audio, including replay. Acentric checks PCM length and the total
PCM bytes before sending. OpenAI checks container decoding and duration. `audio_too_large`
is a non-retryable `invalid_request`. The runtime estimates PCM context at 600 tokens per minute and charges the provider's reported token counts once.

### Client-side video on GPT-6.3 Astra

The [video understanding tool](https://developers.openai.com/api/docs/guides/tools-video-understanding)
is available on API keys only. A conversation with a video reference offers one
`video_read` tool with `execution: "client"`. Each user `input_video_reference` uses
the same execution mode and an actor-linked digest as its `video_id`. Recordings from
tools follow the same labeling and ordering rules as audio. No original is uploaded.

Stateless replay preserves metadata and completed read calls, their IDs, compression
and reasoning. The matching `video_metadata_call_output` or `video_read_call_output`
contains metadata, timestamped inline JPEG frames and/or WAV audio, or a brief diagnostic.
Include earlier results in inline and audio limits. Usage is charged as reported, with
no per-read fee. Models without video receive neither calls nor outputs.

### Reasoning comes back sealed

[Persistent reasoning](https://developers.openai.com/api/docs/guides/persistent-reasoning)
is available on GPT-6.3 Astra with an API key. With `reasoningMode: "persistent"`,
send `reasoning: {experimental: {persistent: {deadline: "24h"}}}` and the hosted
`clock` tool on each turn request and native compaction. Keep stateless HTTP and encrypted reasoning. Replay
`reasoning_deadline`, `current_time_reminder`, `clock_call` and `clock_call_output`
in order. The returned UTC cutoff survives compaction and tool work under [HAR-035].
After manual compaction of a completed persistent turn, keep one `configuration_update`
with the persistent settings after the sealed replacement and before new input. A new
task then starts its own window. Replay that item in place. Never append another
update to extend an active turn.

Each fixed-level call sends `reasoning: {effort, summary: "auto", context: "all_turns"}` and asks for
`reasoning.encrypted_content`. A model receives its own reasoning items in their original order.
When switching OpenAI API models omit incompatible reasoning items, keeping the messages,
tool calls and results. The stored answers remain intact.

### Instructions are the first developer message

The system prompt goes as a `developer` message at the head of the input, not as `instructions`.
On Astra and Sol, `instructions` would apply only to the call that sent it. A change to the
developer message is a change to the prefix, and OpenAI drops the reasoning after it.

### A level changes in place

A level change is a `configuration_update` item with `reasoning.effort`.

### Tools change in place

A tool is given with an `additional_tools` item, `role: "developer"`, at the end of the
conversation. A tool is taken away with `tool_choice: {type: "allowed_tools", mode: "auto",
tools}`, which names those the model may call, web search among them where it is on, or with
`tool_choice: "none"` when there are none. Adding a tool to the call's own list would drop the
reasoning on Astra and Sol.

### Web search is OpenAI's own

The tool `web_search`, at $10 per 1,000 searches. It is one of the tools, so turning it on or off
changes the tools.

### Compaction is the whole conversation

A compaction call ends its input with a `compaction_trigger` item. The item that comes back
stands for everything before it.

### An answer is priced by the tier that served it

The engine asks for no tier, but an organisation can have one set for it. The answer's
`service_tier` multiplies the price by the model's `multipliers`. A call asked for as `priority`
comes back as `fast`. [Astra supports Fast](https://developers.openai.com/api/docs/guides/latest-model)
at twice the standard rate. Only Sol takes `ultrafast`. Only Terra and Luna take `flex`. An
answer from a tier the model does not take has no cost estimate. A background answer says
`default` and omits its discount, so it is priced as `default`. The engine never asks for one.

## Cache

OpenAI caches on its own, up to the end of the newest message it can, once a call is 1,024
tokens or more. `prompt_cache_options.ttl` asks for how long.

| Retention | Asked for as                        | Kept for   | Write |
| --------- | ----------------------------------- | ---------- | ----- |
| `30m`     | nothing, or `ttl: "30m"`            | 30 minutes | 1.25× |
| `12h`     | `ttl: "12h"`                        | 12 hours   | 2.5×  |

A call that asks for no time has its writes at `30m`. Usage says how many tokens were written at each, in
`input_tokens_details.cache_write_tokens_details` (`ttl_30m_tokens`, `ttl_12h_tokens`), and each
is priced at its own.

### A call can ask for its cache to be kept 12 hours

A call that asks for `30m` or `12h`, its model's retentions, sends `prompt_cache_options: {ttl}`
with it. One that asks for none sends no `prompt_cache_options`. A retention its model does not
have is `invalid_request`, and nothing is sent.

## Failures

| OpenAI says                                         | The engine's failure | Tried again |
| --------------------------------------------------- | -------------------- | ----------- |
| `context_length_exceeded`, or `exceeds the context window` | `context_length` | after compacting |
| 429, `slow_down`                                    | `rate_limit`         | yes, after `retry-after` |
| 503 `server_is_overloaded`                          | `overloaded`         | yes         |
| `insufficient_quota`, `credit_balance_exhausted`, `api_key_spend_limit_exceeded`, other spend or usage limits | `rate_limit` | no |
| 401, 403                                            | `auth`               | no          |

OpenAI never refuses reasoning: it drops what is no good without a word. So there is no
`stale_reasoning` failure.

## Checked with real calls

On 2026-12-13, with GPT-6.3 Astra, GPT-6.2 Sol, GPT-6.1 Terra and GPT-6 Luna,
all four same-model controls kept their reasoning. All twelve cross-model pairs
reported `model_mismatch` in `input_transformations`. These were API-key tests only.

After manual compaction of a completed persistent turn, a new question inherited the
previous deadline. Repeating the persistent settings in a configuration update after
the compaction item started a fresh window.

The older checks below used the previous Astra (6.2).

On 2026-12-09, reading `input_transformations`:

- Astra and Sol drop reasoning after a change to the developer message, and after a tool is
  added (`prefix_mismatch`). Terra and Luna keep it after both.
- Astra and Sol take `low` to `max`. Terra and Luna take `none` too. All four refuse `minimal`,
  and default to `medium` and `all_turns`. All four take `all_turns` and `current_turn`.
- A call of 915,000 tokens is taken, and one of 930,000 is `context_length_exceeded`: "Your
  input exceeds the context window of this model". On Luna, 921,006 tokens are taken and
  923,006 are not: the limit is 922,000.
- `configuration_update` and `additional_tools` items are taken.
- A `compaction_trigger` call returns only the compaction item, with no `configuration_update`.
  After a compaction, the engine sends calls with the actor's own level again, so nothing is
  lost.

On 2026-12-09, asking each tier for a short answer:

- `priority` is taken by all four, and comes back as `fast`.
- `ultrafast` is taken by Astra and Sol, and comes back as `ultrafast`. Luna refuses it.
- `flex` is taken by Luna, and refused by Sol: "Use background=true with
  background_options.completion_window instead."
- A background call comes back `queued`, with `service_tier: "default"` and no window.
- The tiers Luna names are `auto`, `default`, `fast`, `flex` and `priority`.

On 2026-12-09, changing a conversation's tools:

- On Sol, an `additional_tools` item keeps the reasoning, and the tool it gives can be called.
  The same tool added to the call's list drops the reasoning (`prefix_mismatch`).
  `tool_choice: allowed_tools` keeps it too, and the model does not call a tool left out.

On 2026-12-09, asking for each retention:

- `prompt_cache_options: {ttl: "12h"}` and `{ttl: "30m"}` are taken. Usage puts the write in
  `ttl_12h_tokens` or `ttl_30m_tokens`, and the engine's price for a 12h write is 2.5× the
  input.
