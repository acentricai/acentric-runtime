---
title: Providers, Models & Usage
description: Connect API-key providers and ChatGPT/Claude subscription plans, manage reasoning levels and prompt caching, switch providers mid-conversation, and track exact token usage and cost.
---

# Providers, Models & Usage

Acentric separates **agents** from **model credentials**. An agent declares which providers it supports; your server holds the sealed **model accounts**; and each actor picks its provider, model, reasoning effort, and account mapping — and can even switch models or providers mid-conversation.

---

## Supported providers

Query `GET /v1/providers` at any time to see the providers enabled on your server, their exact model catalogs, capabilities, and pricing:

| Provider | ID | Auth type | Native Web Search | Compaction Mode | Notes |
| --- | --- | --- | --- | --- | --- |
| **Anthropic** | `anthropic` | API key | Yes | `older` | Supports `5m` / `1h` prompt caching and mid-conversation effort updates. |
| **OpenAI** | `openai` | API key | Yes | `all` | Supports `30m` / `12h` prompt caching, mid-conversation effort & tool updates. |
| **Fireworks** | `fireworks` | API key | No (uses fallback search) | `summary` | Supports `prompt_cache_key` caching; text-only models safely downgrade images/files. |
| **ChatGPT Plan** | `chatgpt` | Sign in with ChatGPT (`callback_url`) | Yes | `all` | Off by default; enable with `ACENTRIC_CHATGPT=on` (SQLite only). |
| **Claude Plan** | `claude` | Sign in with Claude Code (`code`) | Yes | `inside` | Off by default; enable with `ACENTRIC_CLAUDE=on` (SQLite only). |

> **Resource sizing for Claude Plan (`ACENTRIC_CLAUDE=on`)**
>
> Claude Plan runs via the official Claude Agent SDK / Claude Code process. Each active turn on a Claude Plan spawns a Claude Code session consuming a few hundred megabytes of RAM (bounded by `ACENTRIC_CLAUDE_SESSIONS` and reaped after `ACENTRIC_CLAUDE_IDLE`, default `2m`).

---

## Model accounts & routing

A **model account** (`acc_...`) is either an API key added via `POST /v1/accounts` or a signed-in subscription plan created via `POST /v1/sign-ins` + `POST /v1/sign-ins/{signIn}/complete`.

- **Validated before storing:** API keys (and optional custom `baseUrl` where supported) are verified live against the provider before being sealed at rest with `ACENTRIC_SECRET_KEY`.
- **Automatic token renewal:** For signed-in plans (`chatgpt`, `claude`), Acentric renews credentials automatically. If a plan session is signed out externally, Acentric marks it `signedOut` and you can re-authenticate in place with `POST /v1/sign-ins` (`{ "account": "acc_..." }`) without changing its ID or breaking actors.
- **Defaults & per-actor routing:** The first account added for a provider becomes its default. Each actor has an optional `accounts` map (`{ "<provider>": "<accountId>" }`) falling back to each provider's default — and subagents inherit their parent's account map automatically.
- **Zero-downtime account swaps:** You can update an actor's `accounts` via `PATCH /v1/actors/{actor}` **even while the actor is `working`**. If a turn failed due to a revoked key, swap the account and call `POST /v1/actors/{actor}/retry`.
- **Safe deletion:** An account referenced by any non-archived actor cannot be deleted (`409 conflict`). Deleting a plan account also signs it out cleanly.

---

## Reasoning efforts & mid-conversation changes

For fixed reasoning effort, set `model.reasoning` to one of these levels.

`low` · `medium` · `high` · `xhigh` · `max`

Each provider maps these levels to its native reasoning parameters.

When you change an actor's reasoning effort while `idle` (`PATCH /v1/actors/{actor}`):

- On providers that support **in-place mid-conversation effort updates** (`anthropic` via `output_config`, `openai` via `configuration_update`), Acentric appends a provider-specific `native` control entry instead of changing the top-level request header — **preserving prompt cache hits** across the level change.
- On providers without in-place updates (`fireworks`, `chatgpt`, `claude`), the new effort takes effect directly on the next call.

---

## Persistent reasoning on GPT-6.3 Astra

For long tasks on the OpenAI API, create the actor with this model or send the same body to `PATCH /v1/actors/{actor}` while it is idle.

```json
{
  "model": {
    "provider": "openai",
    "id": "gpt-6.3-astra",
    "reasoningMode": "persistent"
  }
}
```

Omit `reasoning` when you set `reasoningMode`. To return to fixed effort, patch the actor with `{"model":{"reasoning":"high"}}`. Choose a fixed effort when switching to ChatGPT or another model.

The runtime sends the [hosted clock and persistent reasoning settings](https://developers.openai.com/api/docs/guides/persistent-reasoning) with `store: false`. It saves the replay history locally. Tools, retries, compaction and restarts share the turn's 24-hour window. Manual compaction after a completed turn preserves a fresh window for the next task. The actor can finish earlier. A step already underway can finish after the cutoff.

You can interrupt the turn as usual. If time runs out, `lastTurn.end` is `failed` and `lastTurn.reason` is `reasoning_deadline_exceeded`. Inspect prior tool results before sending a new input, especially if a tool could have made an external change. The runtime keeps expired work in the message log and leaves it out of future model requests.

---

## Prompt caching & reasoning continuity

Acentric is engineered to keep prompt caches hot on long-running actors:

- **Cache-stable scaffold:** System instructions never embed ticking clocks, live task lists, or mutable MCP schemas.
- **Reasoning preservation:** Model reasoning blocks (including Anthropic adaptive thinking signatures and OpenAI encrypted reasoning items) are persisted and sent back across turns and native compactions.
- **Reasoning watermark:** Every assistant message records a SHA-256 fingerprint of `(systemPrompt, offeredTools, webSearch, video availability, reasoning mode)`. For models whose reasoning signatures are cryptographically bound to prior prompts/tools (`bindsReasoning`), changing instructions, tools, or accounts automatically advances the watermark so older reasoning is stripped cleanly (`WithoutReasoning`) without causing provider errors — and if a provider still rejects stale reasoning, Acentric retries once with the watermark advanced.

---

## Switching OpenAI API models

Each model reuses only its own encrypted reasoning. Switching models keeps visible answers,
tool calls and results. The original reasoning remains in the stored conversation.

## Cross-provider handoff

Because Acentric stores the full conversation log in a provider-neutral structure, you can move an `idle` actor to a different model — or a completely different provider — at any point with `PATCH /v1/actors/{actor}`:

```sh
curl -sS -X PATCH "$URL/v1/actors/$ACTOR" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{"model": {"provider": "openai", "id": "gpt-6.2-sol", "reasoning": "high"}}'
```

When projecting history to the new provider, Acentric automatically:

1. Translates foreign assistant messages (text + tool calls) into the target provider's native format while stripping foreign reasoning blocks.
2. Normalizes tool-call IDs to a universal safe alphabet (`1–64` `[A-Za-z0-9_-]`) accepted by every provider.
3. Sends images, files, audio and video references according to the model’s `input` list. Unsupported parts become text placeholders. Audio and video are available on `openai` with `gpt-6.3-astra` and an API key.
4. Projects readable native compactions (`older`) as portable `<summary>` blocks, or falls back past opaque compactions (`all`) to an earlier checkpoint or raw history.
5. Filters provider-specific `native` control items so they are only ever sent to the provider that created them.

---

## Usage & cost tracking

Every model call — including compaction calls, web searches, and subagent turns — is recorded with exact input tokens, cache-write tokens, cache-read tokens, output tokens, long-context tier pricing, latency, and estimated USD cost:

- **Aggregate rollups:** `GET /v1/usage` supports filtering and grouping (`by=agent`, `actor`, `root`, `account`, `provider`, `model`, `day`, `hour`, `failure`, `kind`, `version`, with timezone support).
- **Subagent tree rollups:** `GET /v1/usage?root=<actorId>&by=provider` sums the parent and every descendant subagent together.
- **Per-call ledger:** `GET /v1/usage/calls` lists individual model calls (newest first, cursor-paginated).
- **Per-actor summary:** `GET /v1/actors/{actor}/usage` returns totals for one actor.

For subscription plans (`chatgpt`, `claude`), Acentric records API-equivalent estimated costs so you can track spend and token consumption consistently across every provider.

---

## Next

- [Auth, Secrets & Security](./auth-and-security.md)
- [Storage, Backups & Operations](./storage-and-operations.md)
