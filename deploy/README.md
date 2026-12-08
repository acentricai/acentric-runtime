# Deploying Acentric Runtime

This directory contains production deployment templates for `acentric-server` and its sandbox machine daemon (`acentric-machine`).

The Compose stacks and the Kubernetes manifests run the image `ghcr.io/acentricai/acentric-runtime`, which the release workflow publishes for `linux/amd64` and `linux/arm64`: `latest` and the release's version for a release, `nightly` for the nightly build. It carries `workerd`, which agents' code runs in, and the `acentric-machine` program for every system a machine may be. Build it yourself with `docker build -t acentric-runtime .`, and check it with `scripts/image-smoke.sh acentric-runtime`.

The server reads its settings from its environment (`ACENTRIC_*`, listed at the top of `cmd/acentric-server/settings.go`): it listens on `127.0.0.1:4000` without `ACENTRIC_HOST` and `ACENTRIC_PORT` (the image listens on `0.0.0.0:4000`), and keeps its data in `./data` without `ACENTRIC_DATA` (`/var/lib/acentric` in the image). Two keys are given to it, each in a file of its own by `<name>_FILE`, never kept beside the database:

- `ACENTRIC_SECRET_KEY`: what secrets and the keys of model accounts are sealed with, 32 bytes (`openssl rand -hex 32`). Keep a copy off the machine: without it, what was sealed does not open again. A server without it keeps no secrets.
- `ACENTRIC_ADMIN_KEY`: an API key that may do everything (`openssl rand -hex 24`). Without it, a server that has no key yet makes one, and writes it to `first-admin-key` in its data, for its user alone.

One server runs against a database. A SQLite server locks its data directory; a Postgres server holds a lock on its database for as long as it runs. A second server waits for the lock for `ACENTRIC_DATABASE_WAIT` (default `30s`) and is then refused: a server keeps schedules, the turns it runs, its event stream and its machines' connections in its own memory, so two would run every schedule twice.

## 1. Docker Compose (SQLite — single-node)

Fastest self-hosted deployment with embedded SQLite, Caddy automatic HTTPS, and an optional updater sidecar:

```bash
cd deploy/compose
cp .env.example .env
# Edit .env with your domain name
install -d -m 700 secrets
openssl rand -hex 32 > secrets/secret-key && openssl rand -hex 24 > secrets/admin-key
docker compose up -d

# Optional: enable the updater sidecar
docker compose --profile updater up -d
```

## 2. Docker Compose (PostgreSQL)

Runs `acentric-server` with `--storage-backend=postgres` against PostgreSQL 17:

```bash
cd deploy/compose
cp .env.example .env
docker compose -f docker-compose.postgres.yml up -d
```

> **Note:** Subscription-plan providers (`--enable-chatgpt` / `--enable-claude`) are SQLite single-node only and are intentionally rejected when `--storage-backend=postgres` is configured.

## 3. Linux systemd + Caddy

Install the static `acentric-server` binary to `/usr/local/bin/acentric-server` and the `acentric-machine` binaries to `/usr/local/share/acentric/downloads/{linux,darwin}/{amd64,arm64}/acentric-machine`. Install `workerd` (1.20261110.1, from npm's `@cloudflare/workerd-linux-64` or `@cloudflare/workerd-linux-arm64`) on `PATH`, or name it with `ACENTRIC_WORKERD_BIN`: the server does not start without it. Then:

```bash
sudo install -D -m 644 deploy/systemd/acentric-server.service /etc/systemd/system/acentric-server.service
sudo install -D -m 600 deploy/systemd/acentric.env.example /etc/acentric/server.env
sudo sh -c 'openssl rand -hex 32 > /etc/acentric/secret-key && openssl rand -hex 24 > /etc/acentric/admin-key && chmod 600 /etc/acentric/secret-key /etc/acentric/admin-key'
sudo systemctl daemon-reload
sudo systemctl enable --now acentric-server.service
```

Configure TLS termination with `deploy/systemd/Caddyfile`.

## 4. Kubernetes (Kustomize)

- **SQLite StatefulSet (`deploy/kubernetes/base`)**:
  Create the `acentric-keys` Secret (`secret-key`, `admin-key`) in namespace `acentric`, then:
  ```bash
  kubectl -n acentric create secret generic acentric-keys --from-file=secret-key --from-file=admin-key
  kubectl apply -k deploy/kubernetes/base
  ```
- **PostgreSQL Deployment (`deploy/kubernetes/postgres`)**:
  Create `acentric-postgres` (`database-url`), `acentric-keys` (`secret-key`, `admin-key`), and `acentric-blobs` PVC in namespace `acentric`, then (it runs one replica, and an update stops the old pod before it starts the new one):
  ```bash
  kubectl apply -k deploy/kubernetes/postgres
  ```
- **Ingress overlay (`deploy/kubernetes/ingress`)**:
  Includes SSE/WebSocket-safe timeouts (`proxy-buffering: "off"`).

## 5. While It Runs

- **Watch it.** `/health` answers 200 when it takes requests, and 503 with why when it does not (it is stopping, its database does not answer, or no process runs agents' code); `/health/live` answers 200 while its process is there. With `ACENTRIC_METRICS_PORT`, Prometheus' metrics are at `/metrics` on that port: requests, turns, calls of models and tools (with tokens and cost), what retention removed, backups that failed, and the process. Alert on `/health` not 200 for more than a few minutes, and on `acentric_backup_failures_total` going up.
- **Its log** is a line for each request (with its `requestId`, which every answer says in `x-request-id`) and each turn that ended, and for what failed, with no secret in any: `ACENTRIC_LOG_FORMAT=json` for one JSON object to a line, `ACENTRIC_LOG_LEVEL=debug` for each model and tool call too.
- **Stopping.** Told to stop, the server says so at `/health` for three seconds before it takes no more, for what is in front to send requests elsewhere, and then lets the requests it has finish.
- **Health.** What sends the server requests asks `/health`, and what restarts it asks `/health/live`.
- **Agents' code** runs in `ACENTRIC_CODE_PROCESSES` workerd processes (2 without it, at most 64), each with all of its isolates on one thread.

## 6. Backups, Restoring & Changing the Secret Key

- Change the key secrets are sealed with: give the new one as `ACENTRIC_SECRET_KEY` and the old one in `ACENTRIC_SECRET_KEYS_OLD`, and with the server stopped seal everything again with the new one (SQLite or PostgreSQL); after it, the old key seals nothing and may be taken out:
  ```bash
  acentric-server reseal
  # Or on PostgreSQL:
  acentric-server reseal --storage-backend=postgres --database-url="$ACENTRIC_DATABASE_URL"
  ```
- A data folder of an earlier version has its key in `master.key` beside the database. This version does not read it there: give it as `ACENTRIC_SECRET_KEY_FILE`, from outside the data.
- **Backups.** A server whose database is SQLite backs itself up every `ACENTRIC_BACKUP_EVERY` (24h without it; `off` for none), keeping `ACENTRIC_BACKUP_KEEP` (3) of each kind in `ACENTRIC_BACKUP_DIR` (`<data>/backups`, on the same disk as the data: give another disk's to survive losing that one), and before a new version changes its database. With `ACENTRIC_BACKUP_URL=s3://bucket/folder` each is copied there as well, reached with AWS's own credentials (or at `AWS_ENDPOINT_URL_S3` for R2, MinIO and the like). `GET /v1/backups` says where they stand, `POST /v1/backups` takes one now, and `PUT /v1/backups/settings` sets them through the API in place of the environment's. With Postgres, back the database up with `pg_dump` and the blobs folder as a folder.
- Take one beside a running server, check one, and put one back with the server stopped (a file, `-` for stdin/stdout, or `s3://bucket/folder/name.tar`):
  ```bash
  acentric-server backup /somewhere/acentric.tar
  acentric-server check-backup /somewhere/acentric.tar
  acentric-server restore /somewhere/acentric.tar   # --without-keys to put back all but what a missing key sealed
  ```
  What was in the data is moved into `before-restore-<time>` beside it. `acentric-server compact` gives back to the disk what the database no longer uses, with the server stopped.

## 7. Boat Sandbox Boot Assets

`deploy/sandbox/boot` and `deploy/sandbox/acentric-machine.service` mirror the exact files installed by `sandbox.BoatProvider` inside Boat template snapshots (`/usr/local/lib/acentric/boot` and `/etc/systemd/system/acentric-machine.service`).
