# Docker Compose, behind Caddy

The server and [Caddy](https://caddyserver.com) on one machine with Docker. Caddy gets an HTTPS
certificate for the server's name from Let's Encrypt and renews it.

| File                          | What                                                                    |
| ----------------------------- | ----------------------------------------------------------------------- |
| `docker-compose.yml`          | The server on SQLite, Caddy, and the updater (a profile, off).          |
| `docker-compose.postgres.yml` | The server on a Postgres of its own, and Caddy.                         |
| `.env.example`                | Its settings, copied to `.env`.                                         |
| `Caddyfile`                   | Caddy's, for the address in `ACENTRIC_PUBLIC_URL`.                      |
| `updater.sh`                  | What the updater runs, when the server is asked to take a new version. |

## What it needs

- A machine with Docker and its Compose plugin: 2 CPUs and 4 GB to start, and a disk for what
  the server keeps.
- A name, such as `engine.example.com`, that points at the machine, and ports 80 and 443 of it
  reachable from the internet, for the certificate.

## Running it

On the machine, this folder of the version you run, then the settings and the keys:

```sh
git clone --depth 1 --branch v0.0.1 https://github.com/acentricai/acentric-runtime.git
cd acentric-runtime/deploy/compose
install -m 600 .env.example .env    # then put the name in it
install -d -m 700 secrets
openssl rand -hex 32 > secrets/secret-key    # keep a copy somewhere other than this machine
openssl rand -hex 24 > secrets/admin-key     # the API key that may do everything
chmod 644 secrets/*
docker compose up -d
```

The keys are files the server reads, not settings in its environment, which `docker inspect`
shows. `secrets/` is for this machine's user alone; its files are readable, as the server's
user in the container reads them. `.env` is for this machine's user alone too, as a bucket's key
may be put in it. `docker compose logs server` has the setup token that makes the owner
(`POST /v1/setup`); the API takes the key in `secrets/admin-key` as a bearer.

On Postgres, set `POSTGRES_PASSWORD` in `.env` as well, and
`docker compose -f docker-compose.postgres.yml up -d`. The server's own backups are off there:
back the database up with Postgres' tools, and the volume `acentric_blobs` as a folder.

## What it is

- `server`, from the image of the version in `.env`, on no port of the machine: only Caddy
  reaches it. What it keeps is in the volume `acentric_data`, its backups in `acentric_backups`.
- `caddy`, on ports 80 and 443 (TCP, and UDP for HTTP/3), which starts once the server says it
  is up. Its certificates are in the volume `caddy_data`.

## Backups

The server backs itself up every day, and before an upgrade, into the volume `acentric_backups`
([backups.md](../../docs/self-hosting/backups.md)). Have them copied off this machine as well: set
`ACENTRIC_BACKUP_URL` in `.env` to a bucket, with what reaches it beside it (`.env.example` has
them), and each is copied there too. Or copy one off yourself, for instance from a cron job:

```sh
docker compose exec -T server acentric-server backup - > "acentric-$(date -u +%F).tar"
```

To put one back, with the server stopped:

```sh
docker compose stop server
docker compose run --rm --no-deps -T server restore - < acentric-2026-12-08.tar
docker compose up -d
```

One in the bucket is put back by its URL, in place of `- < file`:
`… server restore s3://my-bucket/acentric/<name>.tar`. What was there is kept in
`/var/lib/acentric/before-restore-<time>`.

## Upgrading

Read the new version's notes in [CHANGELOG.md](../../CHANGELOG.md). When they say this recipe
changed, take this folder from its tag, keeping `.env` and `secrets/`. Then set the new
`ACENTRIC_VERSION` in `.env`, and:

```sh
docker compose pull server
docker compose up -d
docker compose logs -f server
```

A version that changes the database backs it up first, then changes it: its log says each, and
the server answers 503 meanwhile. It is done at `acentric-server <version> listening`, and
`docker compose ps` has the server healthy again.

### Asked through the API

With `COMPOSE_PROFILES=updater` in `.env`, and `docker compose up -d`, an updater runs beside the
server (`updater.sh`). `GET /v1/updates` says which newer version there is, and
`POST /v1/updates/request` asks for it: the updater pulls its image, sets `ACENTRIC_VERSION` in
`.env`, and starts the server on it. When the new one does not become healthy, it puts back the
one before; when the new one had changed the database already, the one before does not start on
it, and its backup from before the upgrade is put back as below. Caddy holds requests for the seconds the server restarts, rather than failing them.

The updater has Docker's socket, which is as much as this machine's root. It runs nothing but
`updater.sh`, from this folder, and takes nothing but an image of the server's. Without the
profile, it is not started.

### Going back

To go back, put back the backup it took before it changed the database, with the version you
had. Its name ends `-before-upgrade-<new version>.tar`, in `/backups`
(`docker compose exec server ls /backups`):

```sh
docker compose stop server
# Set ACENTRIC_VERSION in .env back to the version you had, then:
docker compose run --rm --no-deps -T server restore /backups/<name>.tar
docker compose up -d
```

The version you had does not start on the changed database without it, and says so.

## Other ports

Where 80 and 443 are taken, set `ACENTRIC_HTTP_PORT` and `ACENTRIC_HTTPS_PORT`, and put the HTTPS
port in `ACENTRIC_PUBLIC_URL` too. People then use that address: plain HTTP is sent to port 443.

## Tested

`test.sh` brings it up with Caddy's own certificate for `localhost`, and checks through Caddy
that HTTPS works and HTTP is sent to it, that the server is on no other port and its keys are in
no environment, that its install script has its address, that an agent deploys, that an actor's
events come as they happen, and that a machine's daemon enrols and stays connected through Caddy
when it is told Caddy's authority with `SSL_CERT_FILE`, and does not when it is not; that a
backup is taken and put back, and one copied to a bucket at a store that speaks S3's API
(versitygw) and put back from it. CI runs it.
