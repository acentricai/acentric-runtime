# Machines, Go Daemon & Sandboxes

Defines unified **machines** (`connected` hosts and engine-managed `sandbox` compute), the pure-Go **`acentric-machine`** daemon (Ed25519 WS tunnel, `bash`, `show`, `$ACTOR_DIR`, Engine-proxied `tools` CLI), and **sandbox providers**, **sandbox accounts**, and **templates**.

## 1. Connected Machines, Enrollment & Daemon WebSocket

- `[MACH-001]` `POST /v1/machines` creates a `kind: "connected"` machine (`201 { machine, token, expiresAt }`) with a unique name (`409 name_taken` on duplicate). `POST /v1/machines/{machine}/token` issues a fresh one-time enrollment token (`409 conflict` for sandboxes). `POST /v1/machines/{machine}/enrol` verifies the one-time token and registers the daemon's Ed25519 public key (`200 { id }`), marking `enrolled: true` and invalidating the token.
- `[MACH-002]` Machine management: `GET /v1/machines` lists connected and sandbox machines (`?name=`, `?kind=`, `?account=`), `GET /v1/machines/{machine}` reads by ID or name, `PATCH /v1/machines/{machine}` renames or updates sandbox `idleTimeoutSeconds`, and `DELETE /v1/machines/{machine}` removes the machine (destroying compute at the sandbox provider first unless `?force=true`).
- `[MACH-003]` Outbound daemon WebSocket (`GET /v1/machines/{machine}/connect`): authenticates the daemon using an Ed25519 challenge-response nonce handshake, records `online: true`, `os`, `arch`, `home`, `hostname`, `version`, and `current`, and marks `online: false` on disconnect.

## 2. Direct Machine Commands & Chunked Files

- `[MACH-004]` Direct commands: `POST /v1/machines/{machine}/commands` runs a non-interactive bash command over the daemon WS with full output written to a log file on the machine and returns `MachineCommand` (`id: c1`, exit status, tail, log path, ranMs; `409 machine_offline` if offline). `GET /v1/machines/{machine}/commands`, `GET .../commands/{command}`, and `POST .../commands/{command}/stop` list, inspect, and terminate direct commands.
- `[MACH-005]` Direct chunked files & isolate bridge: `GET /v1/machines/{machine}/files?path=...&from=...&max=...` returns raw file bytes with `x-file-size` header and `PUT /v1/machines/{machine}/files?path=...&from=...` writes up to 8 MiB per chunk. Actor isolate `ctx.machine.read`/`write` proxies through the exact same daemon file RPC.

## 3. Go `acentric-machine` Daemon, `show`, `$ACTOR_DIR` & `tools` CLI

- `[MACH-006]` The Go `acentric-machine` daemon bootstraps from `ACENTRIC_PROVISION` or a provision file, generates and persists its Ed25519 identity on disk, holds an OS `flock` lock, connects outbound over WebSocket, executes bash commands in isolated process groups writing full logs to disk, and provisions a persistent per-actor `$ACTOR_DIR` scratch directory outside `cwd`.
- `[MACH-007]` `show <file>...` CLI helper (symlink to `acentric-machine` on `PATH`): validates PNG/JPEG/GIF/WebP files (up to 5 MiB each, max 5 per command) and reports them over the local Unix IPC socket (`ACENTRIC_IPC_SOCKET` + ephemeral `ACENTRIC_CMD_TOKEN`) so the daemon returns captured images with the command result.
- `[MACH-008]` Engine-proxied `tools` CLI (symlink to `acentric-machine` on `PATH`): supports `tools servers`, `tools search <q>`, `tools describe <name>`, and `tools call <name> '<json>' [--out <path>]` over the local Unix IPC socket → daemon → multiplexed WS → engine. Sealed `ctx.secrets` and MCP headers never leave the engine or enter `bash` environment variables.

## 4. Sandbox Providers, Accounts, Templates & Lifecycle

- `[MACH-009]` Sandbox catalog & accounts: `GET /v1/sandbox-providers` and `GET /v1/sandbox-providers/{provider}` return built-in sandbox backends and sizing capabilities. `GET/POST/GET/PATCH/DELETE /v1/sandbox-accounts` verify credentials via `WhoAmI`, seal API keys at rest, and refuse deletion (`409 conflict`) while sandboxes or custom templates exist.
- `[MACH-010]` Sandbox templates: for `templates: "snapshot"` providers, creating a sandbox account automatically kicks off a `base` template build. `GET/POST/GET/DELETE /v1/sandbox-accounts/{account}/templates` builds/registers custom `script`/`image` templates (`202`), exposes build status & logs, and deletes snapshots at the provider.
- `[MACH-011]` Sandbox provisioning, start/stop, auto-wake & idle sleep: `POST /v1/sandboxes` provisions a `kind: "sandbox"` machine; `POST /v1/machines/{machine}/start` and `POST /v1/machines/{machine}/stop` explicitly power sandboxes (`409 conflict` on `connected` machines); operations targeting an offline sandbox coalesce and auto-wake it transparently; `idle: "engine"` sandboxes sleep automatically once idle past `idleTimeoutSeconds`.
- `[MACH-012]` Authorization: `machines:manage` is required for machine/sandbox/account/template management (`owner` or `engine` key); `machines:run` is required for direct commands and file reads/writes (`403 forbidden` otherwise).
