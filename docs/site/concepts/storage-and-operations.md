---
title: Storage, Backups & Operations
description: SQLite vs. PostgreSQL storage, data retention, automated local and S3/R2/B2 backups, Prometheus metrics, health probes, API limits, and safe upgrades.
---

# Storage, Backups & Operations

Acentric is designed to be simple to operate on a single VPS with SQLite out of the box, while supporting PostgreSQL, automated cloud backups, Prometheus observability, and safe schema upgrades when you run it in production.

---

## Storage backends: SQLite vs. PostgreSQL

Everything Acentric stores lives in two places: a relational database (agents, actors, conversations, mailboxes, tasks, usage, audit log, sealed secrets) and a content-addressed **blobs** folder on disk (`<ACENTRIC_DATA>/blobs`) for conversation attachments and bundles.

| Backend | Configuration | Best for |
| --- | --- | --- |
| **SQLite** *(default)* | `ACENTRIC_STORAGE_BACKEND=sqlite` (stored in `<ACENTRIC_DATA>`) | Single-server deployments, fastest setup, built-in `acentric-server backup` / `restore` / `compact`, and required for `chatgpt` / `claude` subscription plans. |
| **PostgreSQL** | `ACENTRIC_STORAGE_BACKEND=postgres` + `ACENTRIC_DATABASE_URL` | Managed cloud databases (RDS, Neon, Cloud SQL) where you rely on Postgres backups (`pg_dump` / snapshots). Wait for DB readiness at boot with `ACENTRIC_DATABASE_WAIT` (default `30s`). |

> **Use local disk or block storage for `ACENTRIC_DATA`** — never a network filesystem (NFS/EFS) for SQLite. On boot, `acentric-server` acquires an exclusive OS `flock` (`<ACENTRIC_DATA>/server.lock`) to prevent two server processes from opening the same SQLite data directory concurrently.

---

## Automated backups & cloud buckets (SQLite)

Never copy a live SQLite data directory with `cp` or `rsync` while `acentric-server` is running. Instead, Acentric takes consistent online backups automatically:

- **Scheduled backups:** Taken every `ACENTRIC_BACKUP_EVERY` (default `24h`, range `10m` to `1y`, or `off`).
- **Pre-upgrade backups:** Taken automatically before a new server version migrates the database. If this backup fails, the migration does not run and the server refuses to start.
- **On-demand backups:** Triggered via `POST /v1/backups` or `acentric-server backup [file|-]`.

Backups are written to `ACENTRIC_BACKUP_DIR` (default `<ACENTRIC_DATA>/backups`) as `acentric-<time>-<kind>-<version>.tar`, keeping the newest `ACENTRIC_BACKUP_KEEP` (default `3`) of each kind plus up to 2 pre-upgrade backups.

### Replicating backups to S3, Cloudflare R2, or Backblaze B2

Set `ACENTRIC_BACKUP_URL=s3://my-bucket/acentric` (plus `AWS_ENDPOINT_URL_S3` for R2, B2, or MinIO, and standard AWS credentials or IAM roles) to automatically upload every completed backup and mirror retention in your bucket.

You can also configure backup cadence and bucket credentials dynamically through the API via `PUT /v1/backups/settings` (credentials are sealed with `ACENTRIC_SECRET_KEY`).

### Verifying & restoring backups

```sh
# Verify database integrity, blob digests, and sealing key availability
acentric-server check-backup s3://my-bucket/acentric/acentric-2026-12-11T03-00-00Z-scheduled-0.0.1.tar

# Restore (with the server stopped; moves existing data to before-restore-<time>)
acentric-server restore s3://my-bucket/acentric/acentric-2026-12-11T03-00-00Z-scheduled-0.0.1.tar
```

`check-backup` exits with code `3` if the server is missing a sealing key needed to decrypt secrets inside the backup.

---

## Data retention & disk compaction

By default, Acentric keeps data indefinitely. To automatically prune old records on an hourly sweep, set any combination of:

- `ACENTRIC_RETAIN_ARCHIVED` — delete archived actors (and their conversations, tasks, stores, and actor-only blobs) after e.g. `90d`
- `ACENTRIC_RETAIN_USAGE` — delete model call usage records after e.g. `365d`
- `ACENTRIC_RETAIN_AUDIT` — delete audit log entries after e.g. `365d`

*(Each accepts `1h` to `36500d`.)* Sweeps are recorded in the audit log as `retention.removed`. To immediately reclaim free space in SQLite on disk while the server is stopped, run:

```sh
acentric-server compact
```

---

## Health probes, metrics & logging

- **Liveness probe:** `GET /health/live` — returns `200` as soon as the process is alive (even during a database upgrade so orchestrators don't kill-loop it).
- **Readiness probe:** `GET /health` — returns `200` when ready for traffic, or `503` (`"upgrading": true`) while a startup backup/migration is running.
- **Version status:** `GET /v1/health` — returns `{ ok, version, channel }`.
- **Prometheus metrics:** Enable a dedicated metrics listener with `ACENTRIC_METRICS_PORT` (or `ACENTRIC_METRICS_ADDR`, e.g. `127.0.0.1:9090`) exposing turn counts (`acentric_turns_*`), model call latency (`acentric_model_call_duration_seconds`), backup failures (`acentric_backup_failures_total`), and runtime stats.
- **Structured logging:** Set `ACENTRIC_LOG_FORMAT=json` and `ACENTRIC_LOG_LEVEL=debug|info|warn|error`. Every HTTP response includes an `X-Request-Id` header matching the server logs.

---

## Scaling characteristics & API limits

A single `acentric-server` process scales vertically cleanly — idle actors consume zero CPU/RAM, and active turns spend most of their time waiting on model APIs:

1. **`ACENTRIC_MAX_TURNS`** (default `1000`, max `10000`) bounds concurrent active turns.
2. **Disk latency** (NVMe / fast block storage) is the main throughput bottleneck on SQLite since every turn step commits durably.
3. **`ACENTRIC_CODE_PROCESSES`** (default `2`, max `64`) scales the pool of `workerd` V8 isolate workers executing agent tools and input handlers.

### Hard safety limits

| Resource | Limit |
| --- | --- |
| Actor input JSON with all attachments | `51 MiB` |
| Other HTTP JSON requests (including agent bundle code) | `25 MiB` |
| Machine file read/write chunk | `8 MiB` |
| `code` QuickJS script | `64 MiB` RAM, `10,000` tool calls total, `16` concurrent |
| `bash` command output | `256 MiB` (terminated cleanly if exceeded) |
| `show` images per command | `5` images, `5 MiB` each |
| Actor KV `store` | `10 MiB` per actor |

---

## Upgrades & rollbacks

Database migrations run automatically forward on startup after a mandatory pre-upgrade backup. Older server versions refuse databases migrated by newer versions.

- **Check for updates:** `GET /v1/updates` checks GitHub releases every 6 hours (disable with `ACENTRIC_UPDATE_CHECK=off`). When paired with a sidecar updater (`ACENTRIC_UPDATER_DIR`), trigger updates via `POST /v1/updates/request`.
- **Upgrade connected machines:** After upgrading the server, roll the matching `acentric-machine` binary out to online machines with `POST /v1/machines/upgrade`, and rebuild custom sandbox templates with `POST /v1/sandbox-accounts/{account}/templates/{template}/rebuild`.
- **Roll back a server upgrade:** Stop the server, restore the automatic `*-before-upgrade-*.tar` backup with `acentric-server restore`, and start the previous server version.

---

## Deployment recipes

Production-tested recipes live in the repository's `deploy/` folder:

- **Docker Compose + Caddy** (`deploy/compose`) — Single host with automatic HTTPS, file secrets, backups, and optional sidecar updater.
- **Kubernetes** (`deploy/kubernetes`) — StatefulSet / Deployment manifests behind a Gateway or Ingress.
- **systemd** (`deploy/systemd`) — Native Linux binary managed by systemd.
- **Terraform on AWS** (`deploy/terraform/aws`) — EC2 instance with EBS volume snapshots and S3 backups.
