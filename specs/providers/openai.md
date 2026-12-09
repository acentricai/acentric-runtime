# OpenAI

The Responses API at `https://api.openai.com/v1`, called with an API key. Nothing is stored at
OpenAI: every call is `store: false` and sends the whole conversation.

| Property          | Value                                  |
| ----------------- | -------------------------------------- |
| format            | `openai-responses`                     |
| callIds           | `^[A-Za-z0-9_-]{1,64}$`                |
| chargedPerToken   | yes                                    |
| needsSQLite       | no                                     |
| compaction        | `all`                                  |

## Models

| Model           | Bound     | Dearer above |
| --------------- | --------- | ------------ |
| `gpt-6.2-astra` | yes       | 272,000      |
| `gpt-6.2-sol`   | yes       | 272,000      |
| `gpt-6.1-terra` | no        | 272,000      |
| `gpt-6-luna`    | no        | 272,000      |

Each has a context of 1,050,000 tokens, but reads at most 922,000 of them. Each writes up to
128,000 and takes text, images and files. Above 272,000 tokens, the dearer price is for the
whole call.

## Requests

### Reasoning comes back sealed

Every call sends `reasoning: {effort, summary: "auto", context: "all_turns"}` and asks for
`reasoning.encrypted_content`. A reasoning item is sent back as it came, with the call that
followed it.

### Instructions are the first developer message

The system prompt goes as a `developer` message at the head of the input, not as `instructions`.
On the 6.2 models, `instructions` would apply only to the call that sent it. A change to the
developer message is a change to the prefix, and OpenAI drops the reasoning after it.

### A level changes in place

A level change is a `configuration_update` item with `reasoning.effort`.

### Tools change in place

A tool is given with an `additional_tools` item, `role: "developer"`, at the end of the
conversation. A tool is taken away with `tool_choice: {type: "allowed_tools", mode: "auto",
tools}`, which names those the model may call, web search among them where it is on, or with
`tool_choice: "none"` when there are none. Adding a tool to the call's own list would drop the
reasoning on the 6.2 models.

### Web search is OpenAI's own

The tool `web_search`, at $10 per 1,000 searches. It is one of the tools, so turning it on or off
changes the tools.

### Compaction is the whole conversation

A compaction call ends its input with a `compaction_trigger` item. The item that comes back
stands for everything before it.

### An answer is priced by the tier that served it

The engine asks for no tier, but an organisation can have one set for it. The answer's
`service_tier` multiplies the standard price, by each model's `multipliers`:

| `service_tier`        | Price                                          |
| --------------------- | ---------------------------------------------- |
| `default`, or none    | 1×                                             |
| `flex`                | 0.5×                                           |
| `priority`, `fast`    | 2×                                             |
| `ultrafast`           | 3×, and 6× for an answer from 2027-03-01, Pacific time |
| any other             | no cost                                        |

A call asked for as `priority` comes back as `fast`. Only Astra and Sol take `ultrafast`, and only
Terra and Luna take `flex`, so each model's multipliers name only the tiers it takes, and an
answer from another tier has no cost. A background answer says `default`, not which of its two discounts
(0.7× and 0.6×) it had, so it is priced as `default`. The engine never asks for one.

## Cache

OpenAI caches on its own, up to the end of the newest message it can, once a call is 1,024
tokens or more. `prompt_cache_options.ttl` asks for how long.

| Retention | Asked for as                        | Kept for   | Write |
| --------- | ----------------------------------- | ---------- | ----- |
| `30m`     | nothing, or `ttl: "30m"`            | 30 minutes | 1.25× |
| `12h`     | `ttl: "12h"`                        | 12 hours   | 2.5×  |

| Model           | Input | Write, 30m | Write, 12h | Read  |
| --------------- | ----- | ---------- | ---------- | ----- |
| `gpt-6.2-astra` | 8     | 10         | 20         | 0.4   |
| `gpt-6.2-sol`   | 2     | 2.5        | 5          | 0.1   |
| `gpt-6.1-terra` | 1     | 1.25       | 2.5        | 0.05  |
| `gpt-6-luna`    | 0.1   | 0.125      | 0.25       | 0.01  |

US dollars a million tokens, doubled for a call above 272,000 tokens. A call that asks for no
time has its writes at `30m`. Usage says how many tokens were written at each, in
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
| `insufficient_quota`, `credit_balance_exhausted`, a spend or usage limit | `rate_limit` | no |
| 401, 403                                            | `auth`               | no          |

OpenAI never refuses reasoning: it drops what is no good without a word. So there is no
`stale_reasoning` failure.

## Differs from the docs

- **A missing code.** `api_key_spend_limit_exceeded` is not one of the limits we know.

## Checked with real calls

On 2026-12-09, reading `input_transformations`:

- Astra and Sol drop reasoning after a change to the developer message, and after a tool is
  added (`prefix_mismatch`). Terra and Luna keep it after both.
- After a switch, Astra reads Astra's, Sol's and Luna's reasoning; Sol reads Sol's and Luna's;
  Terra reads Terra's and Luna's; Luna reads only its own (`model_mismatch` for the rest).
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
