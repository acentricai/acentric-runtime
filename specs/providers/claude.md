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

## Cache

As [Anthropic](anthropic.md#cache), with nothing charged by the token. Claude Code marks what it
caches, and for how long, itself, so a call that names a retention is `invalid_request`.

## Failures

| Claude Code says                                   | The engine's failure | Tried again |
| -------------------------------------------------- | -------------------- | ----------- |
| `terminal_reason` `prompt_too_long` or `blocking_limit`, or `Prompt is too long` | `context_length` | no: there is nothing to compact |
| `authentication_failed`, `oauth_org_not_allowed`, or with no code `Failed to authenticate` or OAuth | `auth`, and the account is signed out | no |
| `account_on_hold`, `verification_required`, `billing_error` | `rate_limit` | no |
| A `rate_limit_event` that is `rejected`, with `errorCode: "credits_required"` | `rate_limit` | no |
| A `rate_limit_event` that is `rejected`            | `rate_limit`         | after `resetsAt` |
| `overloaded`                                       | `overloaded`         | yes         |
| `invalid_request`, `model_not_found`               | `invalid_request`    | no          |

### A failure is read by its code

An answer the SDK makes up itself, when it gives up on a call, carries an `error` code, and the
turn's result a `terminal_reason`. The failure is of the kind they say. Only an answer with no
code is read by its text.

### A used-up plan says which limit, and whether it needs credits

A `rejected` limit's `rateLimitType` is named in the failure: the five-hour limit, the weekly
limit, or the weekly Opus or Sonnet limit. A limit that says `credits_required` lifts only when
credits are bought, so it is not waited for.

## Differs from the docs

- **Warnings are not read.** A `rate_limit_event` that is `allowed_warning` says a limit is
  near, with how much of it is used. We read only `rejected`, and try again a minute later when
  it has no time.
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

On 2026-12-09, Claude Code 2.1.339 with an API key, compacting at a window of 100,000, each
request read on its way to Anthropic:

- Claude Code compacts when a turn starts. The call after it is the summary, as a user message,
  then the newest answer as it was, its thinking block and signature included, then the new
  message. Every call sends `context_management: {edits: [{type: "clear_thinking_20251015",
  keep: "all"}]}`, and no `block_binding`.
- Anthropic does not read that thinking, on Fable 5.2, Opus 5.5 and Sonnet 5.5 alike. With the
  binding beta, the answer says `thinking_dropped` (`prefix_binding_mismatch`). Sent as Claude
  Code sends it, without the beta, the call counts the same input tokens with the block as
  without it, and Fable 5.2 does not refuse it. Before a compaction, the same thinking is counted.
- So after a compaction the model has no reasoning from before it, as `inside` says.
