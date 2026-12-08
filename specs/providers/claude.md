# Claude

A Claude plan, signed in to through Claude Code, and called through the Claude Agent SDK. Claude
Code keeps the conversation as a session, and the engine sends it only what is new. Its models
are Anthropic's, at Anthropic's prices.

| Property          | Value                                  |
| ----------------- | -------------------------------------- |
| format            | `anthropic-messages`                   |
| callIds           | `^[A-Za-z0-9_-]{1,64}$`                |
| chargedPerToken   | no                                     |
| needsSQLite       | yes                                    |
| compaction        | `inside`                               |

## Requests

### One session for each actor

An actor's calls go to one Claude Code session. The session is started again, and resumed,
when what it was started with changes: the model, the level, the instructions, the tools, web
search, or where to compact. A switch to another provider ends the session.

### Reasoning is Claude Code's to keep

The session holds every answer with its thinking, as Anthropic sent it. The engine sends
`thinking: {type: "adaptive", display: "summarized"}`, and the level as `effort`. No level turns
thinking off.

### Claude Code compacts on its own

The engine says where to compact, as `autoCompactWindow`. Claude Code compacts about 30,000
tokens below that, so the window is set 30,000 above the threshold, and never below 100,000.

### A call is priced as the API would price it

Usage comes from the stream's `message_start` and `message_delta`, and is priced with
Anthropic's prices for the model that answered.

## Failures

| Claude Code says                                   | The engine's failure | Tried again |
| -------------------------------------------------- | -------------------- | ----------- |
| `Prompt is too long`                               | `context_length`     | no: there is nothing to compact |
| `Failed to authenticate`, or OAuth                 | `auth`, and the account is signed out | no |
| A `rate_limit_event` that is `rejected`            | `rate_limit`         | after `resetsAt` |

## Differs from the docs

- **Codes are matched as text.** Claude Code sends codes such as `authentication_failed`,
  `account_on_hold` and `billing_error`, and a `terminal_reason` such as `prompt_too_long`. We
  match the error's text instead, so an account on hold or a billing error looks like any other
  failure, and is tried again.
- **Limits are read only when they stop a call.** A `rate_limit_event` also warns before the
  limit, says which limit it is (five-hour, weekly, Opus-only) and says when credits are needed.
  We read only `rejected`, and try again a minute later when it has no time.
- **Compaction costs are not counted.** Claude Code counts what its compaction costs only in
  `modelUsage`, which we do not read.
- **Compaction runs 33,000 tokens below the window.** That is what the docs say now, against the
  30,000 we allow. The engine still compacts before its threshold.

## Checked with real calls

On 2026-12-09, through the Agent SDK, signed in to a Claude plan:

- `resetsAt` is in seconds. A `rate_limit_event` comes with every call, `allowed` or not, with
  how much of each window is used.
- A Fable 5.2 session resumed with another system prompt answers without a failure.
- After a compaction, the transcript holds one summary message, and no thinking from before it.
- `modelUsage` counts the compaction, and Claude Code's own small calls, at list prices.
- `strictMcpConfig` keeps the account's claude.ai connectors out of the session.
- The models' window is 1,000,000 tokens.
