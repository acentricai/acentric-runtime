# Deploying Acentric Runtime

Recipes for running `acentric-server`, each in a folder of its own with a README that says how,
and a `test.sh` that CI runs on it:

| Recipe                               | What                                                                                   |
| ------------------------------------ | -------------------------------------------------------------------------------------- |
| [`compose`](compose/)                | Docker Compose on one machine, behind Caddy: on SQLite, or on a Postgres of its own.   |
| [`systemd`](systemd/)                | The static program as a systemd service, with workerd beside it, behind Caddy.         |
| [`kubernetes`](kubernetes/)          | Kustomize: a StatefulSet of one, behind a Gateway or an Ingress, or on Postgres.       |
| [`terraform/aws`](terraform/aws/)    | One EC2 instance with Terraform: the systemd recipe, its data on a volume of its own, backups in S3. |

`sandbox` has the files a Boat sandbox's template is made with, for machines that run in one.
`anthropic-stand-in.js` is what the tests run in place of Anthropic's API.

## What every recipe runs

The image `ghcr.io/acentricai/acentric-runtime`, which the release workflow publishes for
`linux/amd64` and `linux/arm64`: tagged with the release's version (such as `0.0.1`, its tag
`v0.0.1` without the `v`) and `latest` for a release, and `nightly` for the nightly build. It
carries `workerd`, which agents' code runs in, and the `acentric-machine` program for every
system a machine may be. The systemd recipe runs the release's programs themselves:
`acentric-server_<os>_<arch>` and `acentric-machine_<os>_<arch>`, checked against its
`SHA256SUMS.txt`. Build the image yourself with `docker build -t acentric-runtime .`, and check
it with `scripts/image-smoke.sh acentric-runtime`.

The server reads its settings from its environment (`ACENTRIC_*`, listed at the top of
`cmd/acentric-server/settings.go`): it listens on `127.0.0.1:4000` without `ACENTRIC_HOST` and
`ACENTRIC_PORT` (the image listens on `0.0.0.0:4000`), and keeps its data in `./data` without
`ACENTRIC_DATA` (`/var/lib/acentric` in the image). Two keys are given to it, each in a file of
its own by `<name>_FILE`, never kept beside the database:

- `ACENTRIC_SECRET_KEY`: what secrets and the keys of model accounts are sealed with, 32 bytes
  (`openssl rand -hex 32`). Keep a copy off the machine: without it, what was sealed does not
  open again. A server without it keeps no secrets.
- `ACENTRIC_ADMIN_KEY`: an API key that may do everything (`openssl rand -hex 24`). Without it,
  a server that has no key yet makes one, and writes it to `first-admin-key` in its data, for
  its user alone.

Its log has the setup token, once, while it has no owner: `POST /v1/setup` with it makes the
owner. The API takes the admin key as a bearer.

One server runs against a database. A SQLite server locks its data directory; a Postgres server
holds a lock on its database for as long as it runs. A second server waits for the lock for
`ACENTRIC_DATABASE_WAIT` (default `30s`) and is then refused: a server keeps schedules, the
turns it runs, its event stream and its machines' connections in its own memory, so two would
run every schedule twice.

## Postgres

`compose/docker-compose.postgres.yml` and `kubernetes/postgres` run the server with
`ACENTRIC_STORAGE_BACKEND=postgres` and `ACENTRIC_DATABASE_URL`, its blobs in a folder of their
own on a volume. The server's own backups are off there: back the database up with `pg_dump`, and the blobs'
folder as a folder. Subscription-plan providers (`ACENTRIC_CHATGPT=on`,
`ACENTRIC_CLAUDE=on`) are for SQLite on one machine, and are refused on Postgres.

## While it runs

- **Watch it.** `/health` answers 200 when it takes requests, and 503 with why when it does not
  (it is stopping, its database does not answer, or no process runs agents' code);
  `/health/live` answers 200 while its process is there. With `ACENTRIC_METRICS_PORT`,
  Prometheus' metrics are at `/metrics` on that port: requests, turns, calls of models and tools
  (with tokens and cost), what retention removed, backups that failed, and the process. Alert
  on `/health` not 200 for more than a few minutes, and on `acentric_backup_failures_total`
  going up.
- **Its log** is a line for each request (with its `requestId`, which every answer says in
  `x-request-id`) and each turn that ended, and for what failed, with no secret in any:
  `ACENTRIC_LOG_FORMAT=json` for one JSON object to a line, `ACENTRIC_LOG_LEVEL=debug` for each
  model and tool call too.
- **Stopping.** Told to stop, the server says so at `/health` for three seconds before it takes
  no more, for what is in front to send requests elsewhere, and then lets the requests it has
  finish. Give it a minute: each recipe does.
- **Health.** What sends the server requests asks `/health`, and what restarts it asks
  `/health/live`.
- **Agents' code** runs in `ACENTRIC_CODE_PROCESSES` workerd processes (2 without it, at most
  64), each with all of its isolates on one thread.
- **What is in front** must pass WebSockets (machines' daemons), not buffer responses (actors'
  event streams), leave a quiet connection open for an hour, and take a request of 40 MB (a
  deployment's code). Each recipe's Caddyfile, HTTPRoute and Ingress do.

## Backups

- A server whose database is SQLite backs itself up every `ACENTRIC_BACKUP_EVERY` (24h without
  it; `off` for none), keeping `ACENTRIC_BACKUP_KEEP` (3) of each kind in `ACENTRIC_BACKUP_DIR`
  (`<data>/backups` without it; each recipe puts them on a volume or folder apart from the
  data's), and before a new version changes its database. With
  `ACENTRIC_BACKUP_URL=s3://bucket/folder` each is copied there as well, reached with AWS's own
  credentials (or at `AWS_ENDPOINT_URL_S3` for R2, MinIO and the like). `GET /v1/backups` says
  where they stand, `POST /v1/backups` takes one now, and `PUT /v1/backups/settings` sets them
  through the API in place of the environment's.
- Take one beside a running server, check one, and put one back with the server stopped (a
  file, `-` for stdin/stdout, or `s3://bucket/folder/name.tar`):
  ```bash
  acentric-server backup /somewhere/acentric.tar
  acentric-server check-backup /somewhere/acentric.tar
  acentric-server restore /somewhere/acentric.tar   # --without-keys to put back all but what a missing key sealed
  ```
  What was in the data is moved into `before-restore-<time>` beside it.
  `acentric-server compact` gives back to the disk what the database no longer uses, with the
  server stopped.
- Change the key secrets are sealed with: give the new one as `ACENTRIC_SECRET_KEY` and the old
  one in `ACENTRIC_SECRET_KEYS_OLD`, and with the server stopped seal everything again with the
  new one (SQLite or Postgres); after it, the old key seals nothing and may be taken out:
  ```bash
  acentric-server reseal
  # Or on Postgres:
  acentric-server reseal --storage-backend=postgres --database-url="$ACENTRIC_DATABASE_URL"
  ```

## Upgrading

Each recipe's README says how. A new version that changes the database backs it up first, then
changes it, answering 503 meanwhile; a version older than the database refuses to start on it,
and says so. Going back is putting back the backup it took before it changed the database, whose
name ends `-before-upgrade-<new version>.tar`, with the version you had.
`scripts/upgrade-test.sh` checks this, from the last release to this commit and back.

## Boat sandbox boot assets

`sandbox/boot` and `sandbox/acentric-machine.service` mirror the exact files installed by
`sandbox.BoatProvider` inside Boat template snapshots (`/usr/local/lib/acentric/boot` and
`/etc/systemd/system/acentric-machine.service`).
