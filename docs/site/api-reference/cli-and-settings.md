---
title: CLI & Environment Reference
description: Complete reference for acentric-server subcommands and environment variables, acentric-machine CLI commands, and in-shell tools and show helpers.
---

# CLI & Environment Reference

## `acentric-server` Subcommands

| Command | Description |
| --- | --- |
| `acentric-server` / `acentric-server serve` | Starts the HTTP API and durable actor runtime. |
| `acentric-server backup [file\|-]` | Takes a consistent online SQLite + blobs backup while the server runs (`-` writes to stdout). |
| `acentric-server check-backup [file\|-\|s3://...]` | Verifies database integrity, blob digests, and sealing key availability (exits `3` if a key is missing). |
| `acentric-server restore [file\|-\|s3://...]` | Restores a backup while the server is stopped (moves existing data to `before-restore-<time>`). Pass `--without-keys` to restore without decrypting secrets. |
| `acentric-server compact` | Reclaims free disk space in SQLite (`VACUUM`) while the server is stopped. |
| `acentric-server reseal [--data-dir ...] [--storage-backend ...] [--database-url ...]` | Re-encrypts all sealed records with the current `ACENTRIC_SECRET_KEY` while stopped. |
| `acentric-server --version` / `version` | Prints server version and release channel. |

---

## `acentric-server` Environment Variables

`ACENTRIC_SECRET_KEY`, `ACENTRIC_SECRET_KEYS_OLD`, and `ACENTRIC_ADMIN_KEY` can alternatively be loaded from a file by setting `<NAME>_FILE` (mutually exclusive with the direct variable).

### Core & Network

| Variable | Default | Description |
| --- | --- | --- |
| `ACENTRIC_HOST` | `127.0.0.1` | Bind host address. |
| `ACENTRIC_PORT` | `4000` | Listen port (`0` selects any free port). |
| `ACENTRIC_PUBLIC_URL` | *(request host)* | External HTTP(S) URL used by `install.sh` and cloud sandboxes. |
| `ACENTRIC_DATA` | `./data` | Data directory for SQLite database, blobs, and lockfile (`/var/lib/acentric` in Docker). |
| `ACENTRIC_WORKERD_BIN` | *(PATH lookup)* | Explicit path to the `workerd` binary. |
| `ACENTRIC_DOWNLOADS` | *(none)* | Directory containing cross-compiled `acentric-machine` binaries served at `/downloads/machine/...`. |

### Security & Isolation

| Variable | Default | Description |
| --- | --- | --- |
| `ACENTRIC_SECRET_KEY` | *(none)* | 32-byte AES-256-GCM sealing key (64 hex chars or base64). Required to store secrets/accounts. |
| `ACENTRIC_SECRET_KEYS_OLD` | *(none)* | Comma-separated previous sealing keys for zero-downtime key rotation. |
| `ACENTRIC_ADMIN_KEY` | *(auto-generated)* | Static root API key (≥ 24 chars). If unset on first boot, one is written to `<ACENTRIC_DATA>/first-admin-key`. |
| `ACENTRIC_AGENT_NETWORK` | `public` | Outbound egress policy for `workerd` and MCP calls: `public` (blocks private/loopback/metadata IPs) or `any`. |
| `ACENTRIC_AGENT_NETWORK_ALLOW` | *(none)* | Comma-separated private IPs/CIDRs additionally permitted when `ACENTRIC_AGENT_NETWORK=public`. |

### Storage & Concurrency

| Variable | Default | Description |
| --- | --- | --- |
| `ACENTRIC_STORAGE_BACKEND` | `sqlite` | `sqlite` or `postgres`. |
| `ACENTRIC_DATABASE_URL` | *(none)* | PostgreSQL connection URL (when `postgres`). |
| `ACENTRIC_DATABASE_WAIT` | `30s` | Boot wait duration for PostgreSQL readiness. |
| `ACENTRIC_MAX_TURNS` | `1000` | Max concurrent active actor turns (`1–10000`). |
| `ACENTRIC_CODE_PROCESSES` | `2` | Number of `workerd` V8 isolate worker processes (`1–64`). |

### Subscription Plan Providers (SQLite only)

| Variable | Default | Description |
| --- | --- | --- |
| `ACENTRIC_CHATGPT` | `off` | `on` to enable the `chatgpt` plan provider. |
| `ACENTRIC_CLAUDE` | `off` | `on` to enable the `claude` plan provider (via Claude Agent SDK). |
| `ACENTRIC_CLAUDE_IDLE` | `2m` | Idle timeout before reaping a Claude Code session (`10s–24h`). |
| `ACENTRIC_CLAUDE_SESSIONS` | *(auto by RAM)* | Max concurrent Claude Code sessions (`1–1000`). |
| `ACENTRIC_CLAUDE_SDK` | *(auto-managed)* | Path to pre-installed Claude Agent SDK directory. |

### Backups, Retention, Updates & Observability

| Variable | Default | Description |
| --- | --- | --- |
| `ACENTRIC_BACKUP_DIR` | `<ACENTRIC_DATA>/backups` | Local backup archive directory. |
| `ACENTRIC_BACKUP_EVERY` | `24h` | Scheduled backup cadence (`10m`–`365d`, or `off`). |
| `ACENTRIC_BACKUP_KEEP` | `3` | Number of backups retained per kind (`1–1000`). |
| `ACENTRIC_BACKUP_URL` | *(none)* | S3-compatible bucket prefix (e.g. `s3://bucket/prefix`). Uses `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`, `AWS_ENDPOINT_URL_S3`, or IAM role. |
| `ACENTRIC_RETAIN_ARCHIVED` | *(forever)* | Auto-delete archived actors after duration (e.g. `90d`, `1h–36500d`). |
| `ACENTRIC_RETAIN_AUDIT` | *(forever)* | Auto-delete audit events after duration (`1h–36500d`). |
| `ACENTRIC_RETAIN_USAGE` | *(forever)* | Auto-delete usage call records after duration (`1h–36500d`). |
| `ACENTRIC_UPDATE_CHECK` | `on` | `on` or `off` for periodic GitHub release checks. |
| `ACENTRIC_UPDATER_DIR` | *(none)* | Shared directory for an external sidecar updater. |
| `ACENTRIC_LOG_FORMAT` | `text` | `text` or `json`. |
| `ACENTRIC_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error`. |
| `ACENTRIC_METRICS_PORT` | *(disabled)* | Dedicated port on `ACENTRIC_HOST` for Prometheus `/metrics`. |
| `ACENTRIC_METRICS_ADDR` | *(disabled)* | Explicit `host:port` for Prometheus `/metrics` (mutually exclusive with `ACENTRIC_METRICS_PORT`). |

---

## `acentric-machine` CLI

State directory resolution order: `--state-dir`, `ACENTRIC_MACHINE_DIR`, `~/.acentric-machine`.

| Command | Description |
| --- | --- |
| `acentric-machine enrol --server <url> --id <mch_...> --token <tok>` | Enrols this host once with an Ed25519 keypair. |
| `acentric-machine provision <file>` | Enrols from a provision JSON file (`{ serverUrl, machineId, token }`) and removes it. |
| `acentric-machine connect [--background \| --foreground]` | Connects to the engine. Interactive/background installs a `launchd` (macOS) or `systemd --user` (Linux) service; `--foreground` runs attached. |
| `acentric-machine disconnect` | Stops and removes the background service while preserving enrolment. |
| `acentric-machine --version` / `version` | Prints daemon version. |

**Environment variables:** `ACENTRIC_MACHINE_DIR` (state directory), `ACENTRIC_MACHINE_SHELL` (login shell to snapshot env from, or `none`), `ACENTRIC_MACHINE_SERVICE` (service label override, default `dev.acentric.machine`), `SSL_CERT_FILE` (additional trusted CA PEM bundle).

---

## In-Shell Helpers (on `PATH` inside `bash` commands)

### `show`

Attaches up to 5 images (PNG, JPEG, GIF, or WebP; max `5 MiB` each) to the current `bash` tool result for vision-capable models:

```sh
show screenshot.png chart.webp
```

### `tools`

Calls engine-hosted `codemode: true` agent tools and attached HTTP MCP tools over the daemon WebSocket without exposing secrets to the shell:

| Subcommand | Description |
| --- | --- |
| `tools servers` | Lists attached MCP servers and descriptions. |
| `tools search <query> [--server <name>] [--limit <n>]` | Searches available programmatic and MCP tools. |
| `tools describe <name>` | Prints a tool's description and JSON Schema. |
| `tools call <name> ['<json>' \| - \| --in <path>] [--out <path>]` | Calls one tool (accepts inline JSON, piped/heredoc stdin, or `--in <file>`). |
| `tools batch [--concurrency <1..16>] [--in <path>] [--out <path>]` | Runs a JSON array or JSONL stream of `{"name","args?"}` calls concurrently (default concurrency `8`) and outputs an order-preserving JSON array of `{"name","ok","result"\|"error"}`. |
