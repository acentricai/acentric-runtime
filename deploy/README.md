# Deploying Acentric Runtime

This directory contains production deployment templates for `acentric-server` and its sandbox machine daemon (`acentric-machine`).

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

Install the static `acentric-server` binary to `/usr/local/bin/acentric-server` and Linux `acentric-machine` binaries to `/usr/local/share/acentric/downloads/linux/{amd64,arm64}/acentric-machine`, then:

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
  Create `acentric-postgres` (`database-url`), `acentric-master-key` (`master.key`), and `acentric-blobs` PVC in namespace `acentric`, then:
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
