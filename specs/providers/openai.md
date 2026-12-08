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

### Web search is OpenAI's own

The tool `web_search`, at $10 per 1,000 searches. It is one of the tools, so turning it on or off
changes the tools.

### Compaction is the whole conversation

A compaction call ends its input with a `compaction_trigger` item. The item that comes back
stands for everything before it.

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

- **No input limit.** OpenAI reads at most 922,000 tokens of the 1,050,000-token context. The
  catalog has only the context, so the engine's 80% threshold of 840,000 is under the limit, but
  only just.
- **Tools change in place on OpenAI.** The docs add tools with an `additional_tools` item, so the
  prefix stays the same. We send the whole list each call, so a change drops the reasoning on the
  6.2 models.
- **What the compaction call returns is cut down.** The docs say that its output can hold items
  kept from the conversation, and a fresh `configuration_update`, all to be sent back in order.
  We keep only the compaction item. A level changed in place before a compaction may be lost.
- **Some tiers are not priced.** Priority (about 2×), ultrafast (3×, then 6× from 2027-03-01) and
  background (0.7× and 0.6×) answers have no cost. Flex is priced at 0.5×, but the 6.2 models do
  not offer it.
- **A missing code.** `api_key_spend_limit_exceeded` is not one of the limits we know.

## To check with a real call

- Whether Terra and Luna drop reasoning after a change to the prefix. The docs say only the 6.2
  models do.
- Which models read the reasoning of which. The docs say only that a switch to another family, or
  to a less able model, drops it.
- Whether every model takes `reasoning.context: "all_turns"`. The docs name only GPT-5.6 and
  GPT-6.1 Sol.
- Whether `reasoning.summary` fails for an organisation that is not verified.
- The default level of Astra and Sol, which do not take `none`.
