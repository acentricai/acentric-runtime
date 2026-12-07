# Deploying Acentric Runtime

This directory contains production deployment templates for `acentric-server` and its sandbox machine daemon (`acentric-machine`).

The Compose stacks and the Kubernetes manifests run the image `ghcr.io/acentricai/acentric-runtime`, which the release workflow publishes for `linux/amd64` and `linux/arm64`: `latest` and the release's version for a release, `nightly` for the nightly build. It carries `workerd`, which agents' code runs in, and the `acentric-machine` program for every system a machine may be. Build it yourself with `docker build -t acentric-runtime .`, and check it with `scripts/image-smoke.sh acentric-runtime`.

One server runs against a database. A SQLite server locks its data directory; a Postgres server holds a lock on its database for as long as it runs. A second server waits for the lock for `ACENTRIC_DATABASE_WAIT` (default `30s`) and is then refused: a server keeps schedules, the turns it runs, its event stream and its machines' connections in its own memory, so two would run every schedule twice.

## 1. Docker Compose (SQLite — single-node)

Fastest self-hosted deployment with embedded SQLite, Caddy automatic HTTPS, and an optional updater sidecar:

```bash
cd deploy/compose
cp .env.example .env
# Edit .env with your domain name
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
sudo systemctl daemon-reload
sudo systemctl enable --now acentric-server.service
```

Configure TLS termination with `deploy/systemd/Caddyfile`.

## 4. Kubernetes (Kustomize)

- **SQLite StatefulSet (`deploy/kubernetes/base`)**:
  ```bash
  kubectl apply -k deploy/kubernetes/base
  ```
- **PostgreSQL Deployment (`deploy/kubernetes/postgres`)**:
  Create `acentric-postgres` (`database-url`), `acentric-master-key` (`master.key`), and `acentric-blobs` PVC in namespace `acentric`, then (it runs one replica, and an update stops the old pod before it starts the new one):
  ```bash
  kubectl apply -k deploy/kubernetes/postgres
  ```
- **Ingress overlay (`deploy/kubernetes/ingress`)**:
  Includes SSE/WebSocket-safe timeouts (`proxy-buffering: "off"`).

## 5. Master Key Rotation (`reseal`) & Backup Restore

- Rotate `master.key` atomically (works with both SQLite and PostgreSQL):
  ```bash
  acentric-server reseal --data-dir=/var/lib/acentric --new-key=<64-hex-chars>
  # Or on PostgreSQL:
  acentric-server reseal --storage-backend=postgres --database-url="$ACENTRIC_DATABASE_URL" --data-dir=/var/lib/acentric --new-key=<64-hex-chars>
  ```
- Restore a SQLite + blobs backup archive:
  ```bash
  acentric-server restore --archive=/path/to/backup.tar.gz --target-dir=/var/lib/acentric --force
  ```

## 6. Boat Sandbox Boot Assets

`deploy/sandbox/boot` and `deploy/sandbox/acentric-machine.service` mirror the exact files installed by `sandbox.BoatProvider` inside Boat template snapshots (`/usr/local/lib/acentric/boot` and `/etc/systemd/system/acentric-machine.service`).
