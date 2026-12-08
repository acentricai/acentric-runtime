# ChatGPT

A ChatGPT plan, signed in to in a browser, calling OpenAI's Responses API with the plan's access
token. Its models are OpenAI's, at OpenAI's prices.

| Property          | Value                                  |
| ----------------- | -------------------------------------- |
| format            | `openai-responses`                     |
| callIds           | `^[A-Za-z0-9_-]{1,64}$`                |
| chargedPerToken   | no                                     |
| needsSQLite       | yes                                    |
| renewBefore       | 60,000                                 |
| compaction        | `all`                                  |

## Requests

### Calls are OpenAI's, with fewer fields

A call is streamed and `store: false`. It sends no `max_output_tokens`, `metadata` or
`temperature`. Reasoning and instructions are sent as for [OpenAI](openai.md).

### A level does not change in place

A plan's calls do not take a `configuration_update`. A new level is sent with the next call.

### Compaction is asked for with a threshold

A compaction call sends `context_management: [{type: "compaction", compact_threshold: 1000}]`.
Any conversation is longer than that, so the server compacts it. A plan's calls do not take a
`compaction_trigger` item.

### A token is renewed before it ends

An access token that ends within a minute is renewed before the call. A renewal that is refused
signs the account out.

## Failures

As for [OpenAI](openai.md), and:

| ChatGPT says                       | The engine's failure | Tried again |
| ---------------------------------- | -------------------- | ----------- |
| `subscription_sharing_*`           | `auth` or `rate_limit` | no        |
| `chatpass_v2_*`                    | `auth` or `rate_limit` | no        |

## Differs from the docs

- **No public source for the sign-in.** The flow we use has no public documentation:
  `dynamic_agent_client`, the scope `chatgpt.tokens.use.direct`, calls to `api.openai.com`, and
  the `subscription_sharing_*` codes. The flow that Codex uses is public. It signs in as the client
  `app_EMoamEEZ73f0CkXaXp7hrann` and calls `chatgpt.com/backend-api/codex`, with the headers
  `chatgpt-account-id`, `originator` and `x-codex-turn-state`.
- **A used-up plan is not recognised.** Codex's backend answers 429 `usage_limit_reached` with
  `resets_at` when the plan is used up. We do not recognise it, so the reset time is lost.
- **The plan's usage is not read.** The `x-codex-primary-*` and `x-codex-secondary-*` headers,
  and the `codex.rate_limits` event, say how much of the plan is used and when it resets. We
  ignore them.

## To check with a real call

- Which sign-in flow and backend OpenAI means third-party apps to use.
- Whether a plan's calls refuse a `configuration_update`. Codex drops it only for models that do
  not take one.
- Whether a plan refuses calls that are not streamed.
