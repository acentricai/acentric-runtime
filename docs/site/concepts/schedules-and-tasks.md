---
title: Schedules & Background Tasks
description: Run long commands and scripts asynchronously in the background, wake actors on one-shot timers or cron schedules, and run zero-token quiet checks.
---

# Schedules & Background Tasks

Because actors live beyond a single request, they don't need to block a turn waiting for a 10-minute build — or rely on an external cron server to wake up tomorrow morning.

Both long-running work and future wake-ups are first-class durable **tasks** owned by the actor.

---

## Detached background tasks

Both `bash` (on `machine: true` actors) and `code` (on headless `machine: false` actors) accept an optional `wait` parameter (in seconds) and `timeout`:

- **Fast completion:** If the command or script finishes within `wait`, its output returns inline as the normal tool result with no extra notice.
- **Detaching on timeout (or `wait: 0`):** If work is still running when `wait` expires (or if the model passes `wait: 0` to start immediately in the background), the tool call returns right away with a task ID (`b1`, `b2`, … for `bash`; `s1`, `s2`, … for `code`) so the actor can do other work or go `idle`.
- **Single-delivery completion notice:** When the background task finishes (or times out), Acentric records its final status and delivers a single `<notice>` to the actor's mailbox, waking it automatically.
- **Preemption on urgent messages:** If a human or parent sends a new input while the actor is waiting synchronously on a task, Acentric moves the task to the background once it has run for at least `10s` (`TaskFloor`), letting the model read the new message immediately without killing the running task.
- **Cancellation:** Calling `stop({ id: "b1" })` (or `POST /v1/actors/{actor}/tasks/b1/stop`) terminates the task cleanly and suppresses any duplicate completion notice.

Background tasks survive server restarts: `bash` tasks keep running inside detached OS sessions on `acentric-machine`, and `code` tasks replay deterministically from recorded tool results on the next boot.

---

## Self-waking schedules (`schedule`)

Every actor has the built-in `schedule` tool (`t1`, `t2`, …) to wake itself later — once or on a recurring schedule.

### Trigger types

| Trigger | Parameters | Example use case |
| --- | --- | --- |
| **`in`** | Delay in seconds | "Check the deployment health in 10 minutes (`600` seconds)." |
| **`at`** | ISO-8601 timestamp | "Follow up on the invoice at `2026-12-15T09:00:00Z`." |
| **`cron`** | 5-field `expression`, optional `tz` (IANA timezone), optional `maxRuns` | "Every weekday at 09:00 `America/New_York`, summarize open PRs." |

### Action types & zero-token quiet checks

A schedule doesn't always have to pay for an LLM call just to discover nothing changed. `schedule` supports three action types:

1. **Note (`note`)** — Available to all actors. Delivers a written reminder to the actor's mailbox when it fires, always waking the actor.
2. **Script check (`code`)** — Available to headless actors (`machine: false`). Runs a QuickJS script on schedule:
   - Returns `null`, `undefined`, or `false` → **stays quiet** (zero tokens, no LLM turn).
   - Returns any truthy value → wakes the actor with a `<notice>` containing the returned value.
3. **Command check (`bash`)** — Available to machine-enabled actors (`machine: true`). Runs a shell command on the machine:
   - Exits `0` with empty stdout → **stays quiet** (zero tokens, no LLM turn).
   - Exits `0` with non-empty stdout → wakes the actor with a `<notice>` containing stdout.

### Failure handling & `maxRuns`

- **One-shot error:** If a one-shot `code` or `bash` schedule fails (throws or exits non-zero), it immediately wakes the actor with the error notice.
- **Cron error tolerance:** A recurring `cron` schedule tolerates up to **3 consecutive failures** before automatically stopping itself and waking the actor with the failure details.
- **`maxRuns` completion:** When a bounded cron reaches `maxRuns`, it stops cleanly and delivers one final completion notice.

---

## Inspecting and stopping tasks via the API

All tasks — running or completed `bash` (`b1`), `code` (`s1`), and `schedule` (`t1`) tasks — are persisted and inspectable over HTTP:

- **List tasks:** `GET /v1/actors/{actor}/tasks`
- **Read a task:** `GET /v1/actors/{actor}/tasks/{task}`
- **Stop a task or cancel a schedule:** `POST /v1/actors/{actor}/tasks/{task}/stop`

When a conversation is compacted, Acentric includes all live tasks and active schedules in the post-compaction `<notice>` so the model never forgets what is still running or scheduled.

---

## Next

- [Providers, Models & Usage](./providers-and-models.md)
- [Auth, Secrets & Security](./auth-and-security.md)
