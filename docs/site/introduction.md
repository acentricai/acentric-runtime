---
title: What is Acentric?
description: Acentric is the open-source runtime for actors — durable AI agents that outlive a chat, survive restarts, and can be reached from anywhere.
---

# What is Acentric?

**Acentric** is the open-source, self-hosted runtime for **actors** — durable AI agents that live as long as the work does.

Write an agent as TypeScript code, deploy it to your own Acentric server, and run as many actors as you need across any model provider — with API keys or your own subscription plans.

---

## The problem: the chat ended, the work didn't

Most AI agents are still built like chats: you send a prompt, watch it run, wait for it to finish, and prompt it again.

That breaks down the moment work takes longer than a single sitting:

- **The laptop becomes the runtime.** Close the lid, lose the connection, or restart the process and the run dies.
- **Long runs need babysitting.** You keep a terminal open to watch progress, nudge a stalled step, or restart from scratch.
- **Wait time is fragile.** An agent waiting three hours for a pull request review, a webhook, or a human approval shouldn't hold a live process open — or lose its context when it comes back.
- **Crashes cause duplicate side effects.** Without durable step tracking, resuming a broken run means either starting from zero or running a non-idempotent tool call twice.

Today, developers patch around this with glue: a VPS, `tmux`, cron jobs, ad-hoc state files, and custom webhooks. Acentric replaces that glue with a single runtime built for long-lived agents from the ground up.

---

## What is an actor?

An **actor** is an agent that outlives a chat.

Instead of a disposable session tied to one browser tab or terminal, an actor is a durable, addressable instance of an agent with its own conversation history, state, and mailbox:

- **Started by the world, not only by you.** An actor can be triggered by a clock, a webhook, an incoming email, a pull request, an alert, another agent, or a person.
- **Reachable while it runs.** Every actor has an ID and an HTTP API. A reply, an approval, a new instruction, or an external event can reach it at any time — even mid-turn.
- **Survives restarts and long waits.** Every step of a turn is persisted before it executes. If the server crashes or restarts, the runtime picks up from the last committed step. An interrupted tool call is re-run only if the tool explicitly declares itself `retrySafe`. While idle, an actor holds no running process and waits for days or months at zero compute cost.
- **Lives as long as the work does.** Spin up an actor for a 90-second job and archive it when done, or keep one standing watch over a repository, inbox, or customer account for nine months.

> **Agents vs. Actors**
>
> An **agent** is the code you write and deploy (instructions, typed inputs, tools, configuration schema, subagents). An **actor** is one running instance of that agent — one conversation, one mailbox, one state store. A code-review agent might have one actor per repository; a support agent might have one actor per customer.

---

## Why Acentric?

Acentric does one thing — **run actors** — and is built actor-first from end to end:

- **Not a library you embed.** A library leaves you building deployments, an HTTP/SSE API, authentication, scoped keys, secret sealing, background tasks, and streaming yourself. Acentric ships as a complete self-hosted runtime (`acentric-server`).
- **Not workflow plumbing wrapped around a loop.** General workflow engines rely on deterministic code replay, which fights against LLM loops where the model chooses different actions on each run. Acentric's turn engine persists every model call, tool call, and mailbox input directly as an append-only conversation log.
- **Not locked to one model lab.** Run actors on **Anthropic**, **OpenAI**, or **Fireworks** using API keys — or switch an actor's model or provider mid-conversation without losing its history.
- **Bring your own subscription.** Beyond API keys, Acentric supports running actors on a **ChatGPT plan** (via Sign in with ChatGPT) and a **Claude plan** (via the official Claude Code path).
- **Open source and self-hosted.** Apache-2.0 licensed. Run one binary or one Docker image on a laptop, a single VPS with SQLite, or multiple nodes backed by PostgreSQL.

---

## How it works

Getting from zero to live, durable actors takes four steps:

```text
  1. Run the server      →  Start acentric-server (single binary or Docker image)
  2. Connect resources   →  Add model accounts (API keys or plans) + optional machines/sandboxes
  3. Deploy an agent     →  Write an agent with @acentric/agent and deploy versioned code
  4. Reach your actors   →  Create actors, send typed inputs, and stream events from anywhere
```

### 1. Run the server
Start `acentric-server` on your own machine or cloud. Out of the box it uses a local SQLite database with zero external dependencies; when you need horizontal scale or managed storage, point it at PostgreSQL and configure encrypted backups to S3, R2, or B2.

### 2. Add providers and machines
Connect one or more **model accounts** — API keys for Anthropic, OpenAI, or Fireworks, or signed-in ChatGPT / Claude plans. Credentials are sealed at rest with authenticated encryption.

If your actors need a real filesystem and shell, attach **machines** — either your own laptops/servers running the outbound `acentric-machine` daemon (works behind firewalls and NAT) or managed cloud **sandboxes** (Boat) that sleep when idle and wake on demand.

### 3. Write and deploy an agent
Define an agent as TypeScript code using `@acentric/agent`:

- **Instructions** (static or dynamic per actor configuration)
- **Typed inputs** with schemas and handlers (messages, webhooks, approvals, alerts)
- **Tools** (direct tool calls, or **Code Mode** for multi-call scripting, plus per-actor **MCP** servers and web search)
- **Capabilities** like `machine: true`, `webSearch: true`, `mcp: true`, and declared **subagents**
- **Secrets** declared by name, injected at runtime without ever living in source code

Bundle the agent into a single ES module and deploy it via HTTP. Every deploy creates an immutable version (`v1`, `v2`, …) with instant rollback — actors upgrade cleanly at the start of their next turn or stay pinned to a version.

### 4. Create and call actors from anywhere
Create an actor for any unit of work (`POST /v1/agents/{agent}/actors`, optionally keyed by your own `externalId` for idempotency). Send it typed inputs from your app, a webhook, a cron job, a CLI, or another actor. Stream its work in real time over Server-Sent Events (`GET /v1/actors/{actor}/events` with `Last-Event-ID` resume), inspect its conversation log, or interrupt, abort, and retry turns at any time.

---

## Next steps

Follow the 4-part Quickstart to run your first actor end to end:

1. [Set Up the Server](./quickstart/setup-server.md) — Start `acentric-server`, create the owner account, and mint an API key.
2. [Add Providers & Machines](./quickstart/providers-and-machines.md) — Connect a model account and (optionally) a machine or sandbox.
3. [Build & Deploy an Agent](./quickstart/build-an-agent.md) — Write a TypeScript agent with `@acentric/agent` and deploy it.
4. [Create & Call an Actor](./quickstart/call-an-actor.md) — Spawn an actor, send inputs, and stream its work live.

Or dive straight into the [Concepts](./concepts/agents-and-deployments.md) to understand how deployments, durability, tools, machines, subagents, schedules, and providers work under the hood.
