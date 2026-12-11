---
title: Machines & Sandboxes
description: Give actors a real shell and filesystem using your own computers (acentric-machine) or managed cloud sandboxes (Boat).
---

# Machines & Sandboxes

A **machine** gives an actor a real computer to work on: a filesystem, a shell (`bash`), git repositories, compilers, browsers, databases, and CLI tools.

Acentric supports two kinds of machines that behave identically once registered:

- **Connected machines (BYO):** Any macOS (`arm64`, `amd64`) or Linux (`amd64`, `arm64`) computer — a laptop, a build box, a cloud VM, or an on-prem server — running the lightweight `acentric-machine` daemon.
- **Managed sandboxes:** Cloud sandboxes created and managed automatically by Acentric via [Boat](https://boat.dev), with custom disk snapshots (templates) and automatic sleep/wake.

---

## Enabling machines on an agent

Set `machine: true` in your agent definition:

```ts
import { Agent, tool } from '@acentric/agent';
import { z } from 'zod';

export default new Agent({
  providers: [{ id: 'anthropic' }, { id: 'openai' }],
  machine: true,
  configuration: z.object({ repo: z.string() }),
  instructions: ({ configuration, machine }) =>
    `You maintain ${configuration.repo} in ${machine.cwd}. Run tests before finishing.`,
  inputs: {
    message: {
      schema: z.object({ text: z.string() }),
      handler: ({ text }) => text,
    },
  },
  tools: {
    read_changelog: tool({
      description: 'Read CHANGELOG.md from the actor working directory.',
      schema: z.object({}),
      retrySafe: true,
      execute: async (_args, ctx) => ctx.machine.readText('CHANGELOG.md'),
    }),
  },
});
```

When `machine: true`:

- Every actor of that agent **must** be created with a `machine` binding (`{ id, cwd, env? }`), where `id` is a machine's ID (`mch_...`) or name.
- The model receives the **`bash`** tool (and never `code`).
- Agent tools and input handlers can read and write files on the machine directly via `ctx.machine.read(path)`, `ctx.machine.readText(path)`, and `ctx.machine.write(path, data)` (relative paths resolve against `cwd`; absolute and `~` paths are also supported).
- Multiple actors can share the same machine cleanly, each in its own working directory.

### Creating an actor on a machine

```sh
curl -sS "$URL/v1/agents/coder/actors" \
  -H "Authorization: Bearer $KEY" \
  -H 'content-type: application/json' \
  -d '{
    "name": "web-repo",
    "model": { "provider": "openai", "id": "gpt-6.2-sol", "reasoning": "medium" },
    "configuration": { "repo": "acme/web" },
    "machine": {
      "id": "build-box",
      "cwd": "~/work/web",
      "env": {
        "GITHUB_TOKEN": "ghp_..."
      }
    }
  }'
```

Variables in `machine.env` are sealed at rest with `ACENTRIC_SECRET_KEY`, injected into every `bash` command of that actor, and updatable at any time via `PUT` / `DELETE /v1/actors/{actor}/env/{name}`.

---

## Inside `bash`: environment, `$ACTOR_DIR`, `show`, and `tools`

Each `bash` call runs `bash -c "<command>"` in a fresh, non-interactive process inside the actor's `cwd`:

- **User login environment:** On startup, `acentric-machine` captures the host user's login shell environment once (so `PATH`, language toolchains like `go`/`node`/`python`, and Homebrew tools are available automatically; configurable via `ACENTRIC_MACHINE_SHELL`). Non-interactive defaults (`PAGER=cat`, `GIT_PAGER=cat`, `GIT_EDITOR=true`, `GIT_TERMINAL_PROMPT=0`) prevent commands from hanging on prompts.
- **Persistent scratch directory (`$ACTOR_DIR`):** Every actor gets a private directory outside `cwd` that persists across commands — ideal for scratch scripts, notes, and intermediate data without polluting a git checkout.
- **Visual inspection (`show`):** `show <file>...` (on `PATH`) attaches up to 5 images (PNG, JPEG, GIF, or WebP, up to 5 MiB each) directly to the tool result so vision-capable models can inspect screenshots, charts, or UI renders. Attached images are stored as actor-linked blobs.
- **Programmatic tools & MCP (`tools`):** When the agent has `codemode: true` tools or `mcp: true`, `tools` (on `PATH`) lets commands call engine-hosted tools and MCP servers without exposing secrets to the shell.
- **Detached durability:** Every command runs in its own OS process session (`tasks/<actor>/<task>/`). Commands **survive `acentric-machine` restarts, WebSocket drops, and `acentric-server` restarts**. Once reconnected, the daemon reports buffered output and exit status until the engine acknowledges it. Commands exceeding `256 MiB` of output or their `timeout` are cleanly terminated (`SIGTERM`, then `SIGKILL` after 5 s).

---

## Bring-your-own machines (`acentric-machine`)

`acentric-machine` is a single static Go binary that connects **outbound** to `GET /v1/machines/{machine}/connect` over WebSocket — no open inbound ports, VPNs, or public IPs required.

### Enrolment & identity

1. Register a machine via `POST /v1/machines` with `{ "name": "build-box", "agents": ["coder"] }` (or `"agents": "*"` to allow all agents). Only listed agents may bind actors to that machine.
2. The response returns a one-time enrolment `token`.
3. Install, enrol, and connect on the target host:

```sh
curl -fsSL https://engine.example.com/install.sh | sh -s -- --id mch_... --token <token>
```

During enrolment, the daemon generates an **Ed25519 keypair** in `~/.acentric-machine/identity.json`, registers its public key with the server (burning the one-time token), and authenticates every future WebSocket session by signing a fresh challenge nonce.

Running `acentric-machine connect` at a terminal automatically installs a background user service (a `launchd` LaunchAgent on macOS, or a `systemd --user` service on Linux) that restarts on login and crashes. Run `acentric-machine disconnect` to stop and remove the service while keeping the enrolment.

### Remote fleet upgrades

Because `acentric-server` serves `acentric-machine` binaries for `darwin`/`linux` on `amd64`/`arm64`, you can upgrade connected machines remotely after upgrading the server:

- Single machine: `POST /v1/machines/{machine}/upgrade`
- All online machines: `POST /v1/machines/upgrade`

Each daemon downloads the new binary, verifies its SHA-256 digest, validates `--version`, swaps itself in place via `exec`, and reconnects — **without interrupting running commands**.

### Direct operator access

Operators (or scripts with `machines:run`) can also run ad-hoc commands and transfer files directly on any machine outside of an actor:

- `POST /v1/machines/{machine}/commands` (with `command`, `cwd?`, `wait?`, `timeout?`)
- `GET` and `PUT /v1/machines/{machine}/files?path=...` (chunked up to 8 MiB per request)

---

## Managed cloud sandboxes (Boat)

When you don't want to maintain your own servers, connect a [Boat](https://boat.dev) sandbox account (`POST /v1/sandbox-accounts`) and let Acentric provision Linux cloud sandboxes on demand (`POST /v1/sandboxes`).

### Sizes

| Size | vCPU | Memory |
| --- | --- | --- |
| `small` | 2 | 4 GB |
| `default` | 4 | 8 GB |
| `large` | 8 | 16 GB |
| `xlarge` | 16 | 32 GB |

### Templates & fast boot

- **Base template (`base`):** When you add a Boat account, Acentric automatically builds a `base` disk snapshot with `acentric-machine` and its boot service preinstalled.
- **Custom templates:** Run any setup script once (`POST /v1/sandbox-accounts/{account}/templates`) to preinstall toolchains, browsers, or dependencies into a reusable disk snapshot. Rebuild templates with `POST .../templates/{template}/rebuild` after server upgrades so new sandboxes pick up the latest `acentric-machine`.
- **Automatic enrolment:** New sandboxes boot with a one-time `~/.acentric-provision.json` file, enrol automatically over `ACENTRIC_PUBLIC_URL`, delete the provision file, and connect as a normal machine.

### Auto-sleep & wake

Each sandbox has an `idleTimeoutSeconds` (default `3600`, range `60` to `2,592,000` — 1 minute to 30 days). When idle, Boat sleeps the sandbox while preserving its disk. The next `bash` command or file call wakes it automatically and waits for `acentric-machine` to reconnect. You can also control sleep manually with `POST /v1/machines/{machine}/stop` and `POST /v1/machines/{machine}/start`.

---

## Next

- [Subagents](./subagents.md)
- [Schedules & Background Tasks](./schedules-and-tasks.md)
