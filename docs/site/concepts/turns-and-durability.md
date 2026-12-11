---
title: Inputs, Turns, Durability & Compaction
description: How typed inputs, the actor mailbox, step-by-step durable turn execution, crash recovery, and automatic context compaction work.
---

# Inputs, Turns, Durability & Compaction

Acentric's core guarantee is that **an actor never loses its place** — across long waits, concurrent incoming events, server restarts, and conversations that grow past a model's context window.

---

## Typed inputs & the mailbox

External callers communicate with an actor by posting typed **inputs** to `POST /v1/actors/{actor}/inputs`:

```json
{
  "type": "message",
  "externalId": "slack-msg-98124",
  "payload": { "text": "Please review PR #42." }
}
```

When an input arrives, Acentric runs a strict, synchronous ingress pipeline before returning `202 Accepted`:

1. **Archive check:** Archived actors reject inputs with `409 actor_archived`.
2. **Type check:** `type` must be declared in the actor's current deployment `inputs` (`400 unknown_input` otherwise).
3. **Deduplication:** If an input with the same `externalId` already exists on this actor, Acentric returns `202` with `"status": "duplicate"` without running the handler or queueing a second turn — making webhook retries safe by default.
4. **Validation & transformation:** Acentric validates `payload` against the input's Standard Schema and runs its `handler(payload, ctx)` once in `workerd`. Validation failures (`400 invalid_input`) or handler errors are rejected cleanly and never stored.
5. **Enqueue & wake:** The resulting content is persisted in the actor's **mailbox** (`pendingInputs` increments). If the actor is `idle`, it immediately wakes and starts a turn; if it is already `working`, the input waits in order and is drained at the next step boundary.

Inside the model's conversation, each input is wrapped with its type and timestamp:

```xml
<input type="message" at="2026-12-11T06:15:00Z">Please review PR #42.</input>
```

---

## The turn loop

A **turn** is one complete cycle of draining the mailbox and letting the model work until it is done:

1. **Auto-upgrade check:** If the actor follows its agent's active version and a newer deployment exists, Acentric upgrades it before reading the mailbox (see [Agents & Deployments](./agents-and-deployments.md#safe-schema-upgrades-behind)).
2. **Drain mailbox:** All waiting inputs and notices are appended to the conversation log.
3. **Call the model:** Acentric checks whether context compaction is needed, projects the conversation to the actor's provider, and calls the model.
4. **Execute tool calls:**
   - Every tool call requested by the model is **persisted before execution**.
   - If the model calls `spawn_agent` alongside `message_agent` in the same step, `spawn_agent` executes first so `message_agent` can immediately target the new child.
   - Each tool result is stored as soon as it completes, then appended to the conversation in call order along with any new mailbox inputs that arrived mid-step.
5. **Repeat without an arbitrary step cap:** The loop continues calling the model for as long as it requests tools (or returns `pause_turn` for server-side provider work like native web search).
6. **End the turn:** When the model answers with no tool calls, the actor returns to `idle` with `lastTurn.end == "ok"`.

### Mid-turn message preemption

If a human or parent actor sends a new input while the actor is waiting on a long-running `bash` or `code` tool call, Acentric does not block the message indefinitely. Once the task has run past `TaskFloor` (default **10 seconds**), Acentric automatically moves that task to the background so the model can read the new message right away. The background task continues running and delivers a `<notice>` when it finishes.

### Refusals and retries

- **Transient provider failures** (`rate_limit`, `overloaded`, `network`) retry automatically with backoff.
- **Exhausted or fatal errors** (such as an invalid API key) end the turn cleanly with `lastTurn.end == "failed"` and return the actor to `idle`. Once resolved, call `POST /v1/actors/{actor}/retry` to resume.
- **Model refusals** (`stop_reason: refusal`) end the turn with `lastTurn.end == "refused"`. The entries from that refused turn are preserved in the log with `leftOut: true` and are never re-sent to the model on future turns.

### Concurrency control

`ACENTRIC_MAX_TURNS` (default `1000`, range `1–10000`) bounds how many actors may execute a turn simultaneously on one server. Additional waking actors queue fairly and start as slots free up.

---

## Durability & crash recovery

Every state transition in Acentric is persisted **before** acting on it, so killing `acentric-server` mid-turn does not corrupt conversations or silently drop work.

When the server restarts (`RecoverAll`), it scans durable storage and resumes:

1. **Unfinished cascading aborts** recorded before shutdown.
2. **Owed tool calls:**
   - A tool call whose result was already saved before the crash is answered with that stored result — **never executed twice**.
   - An unfinished `retrySafe: true` tool call is re-executed automatically.
   - Built-in idempotent coordination calls (`spawn_agent`, `message_agent`, `stop`) reconcile against what they already created using their call ID.
   - An unfinished `retrySafe: false` tool call (the default for side-effecting tools) is **never re-run**; instead, the model receives an explicit cut-off error explaining that the call was interrupted and may or may not have run, allowing the agent to inspect state and decide safely.
3. **In-flight model calls:** A turn interrupted mid-LLM-request re-issues the model call automatically. To prevent infinite crash loops, if the same model call is cut off by restarts more than 5 times in a row without an answer, the turn fails cleanly.
4. **Running `code` scripts (deterministic replay):** QuickJS `code` tasks record their start timestamp, RNG seed, and every tool call & result. On restart, an interrupted script replays deterministically from the top using its stored results, skips completed tool calls, and resumes right where it left off.
5. **Running `bash` commands:** Machine commands run in their own process session on `acentric-machine`, surviving both server restarts and daemon disconnects; once the machine reconnects, the engine reconciles the final exit status and output.

On graceful shutdown (`SIGTERM`), `acentric-server` stops accepting new turns, drains in-flight turns up to its shutdown deadline, and leaves any remaining durable state cleanly resumable on the next boot.

---

## Context compaction

Long-lived actors accumulate thousands of messages. When a conversation approaches the model's context limit, Acentric **compacts** older history without ever deleting raw entries from the conversation log.

### Automatic and manual triggers

- **Proactive (automatic):** Before each model call, Acentric checks the conversation size (using the provider's latest reported token count plus an estimate of subsequent messages) against the compaction threshold — by default **80% of the model's context window**, automatically lowered when a model has a more expensive long-context pricing tier. You can override thresholds per model in your agent's `providers` array:

```ts
providers: [
  {
    id: 'anthropic',
    compaction: {
      'claude-opus-5-5': {
        thresholdTokens: 150_000,
        retainRecentTokens: 25_000,
      },
    },
  },
]
```

- **Reactive (automatic):** If a provider still returns a context-length error, Acentric compacts once and retries the call automatically.
- **Manual:** Between turns (`idle`), call `POST /v1/actors/{actor}/compact` to compact on demand.

### Non-destructive checkpoints

Compaction never erases `GET /v1/actors/{actor}/messages`. Instead, it stores a compaction checkpoint (`GET /v1/actors/{actor}/compactions`) with `atSeq`, `keepFromSeq` (keeping recent turns fitting `retainRecentTokens`, default `20,000`, never splitting a tool call from its tool result), and `replacement`.

Subsequent model calls receive `[...replacement, ...entries >= keepFromSeq]`, plus a post-compaction `<notice>` summarizing active tasks, subagents, attached MCP servers, and `store` keys so the actor stays oriented.

### Compaction modes by provider

Acentric uses each provider's native compaction when available so model reasoning stays valid across compactions:

| Mode | Providers | How it works |
| --- | --- | --- |
| `older` | Anthropic | Provider produces a signed compaction block replacing older turns; recent turns and their reasoning stay intact. |
| `all` | OpenAI, ChatGPT Plan | Provider compacts the sent prefix into an opaque compaction item; newest user messages fitting `retainRecentTokens` are preserved alongside it. |
| `summary` | Fireworks (and fallback) | The actor's model writes a structured summary replacing older turns (chunked automatically if needed). |
| `inside` | Claude Plan | Claude Code manages compaction internally using the configured threshold; the harness does not run external compaction. |

---

## Next

- [Tools, Code Mode, MCP & Web Search](./tools-and-mcp.md)
- [Providers, Models & Usage](./providers-and-models.md)
