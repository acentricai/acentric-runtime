# Backups

What a server keeps is in its folder of data (`ACENTRIC_DATA`, `/var/lib/acentric` in its
image): a SQLite database, and the images and files of conversations beside it. Copying that
folder while the server runs can give a copy that does not open, so the server takes its backups
itself, and its program has the commands to take, check and put back one.

A server on Postgres takes none of its own: back its database up with Postgres' tools
(`pg_dump`), and its folder of blobs as a folder.

## The server's own

A server backs itself up:

- every `ACENTRIC_BACKUP_EVERY` (`24h` without it; `6h`, `30m`, `7d`…, from ten minutes to a
  year), the first no sooner than a minute after it starts;
- before a new version changes its database, as it starts. If that backup fails, the database is
  not changed and the server does not start;
- when it is asked, with `POST /v1/backups`.

Each goes in `ACENTRIC_BACKUP_DIR`, `<ACENTRIC_DATA>/backups` without it, as
`acentric-<time>-<kind>-<version>.tar` (`scheduled`, `before-upgrade` or `manual`), and is not
begun without room for it on that disk. The newest `ACENTRIC_BACKUP_KEEP` (3) of each kind are
kept, and at most 2 from before an upgrade. `ACENTRIC_BACKUP_EVERY=off` turns both kinds off.
`GET /v1/backups` lists them, says when the next is due and what became of the last one, and
whether the folder is on the data's own disk; each backup taken or failed is in the audit log and
the log, and a failure counts in `acentric_backup_failures_total`.

**Where they go is what they survive.** Beside the data, on its disk, they are there after a bad
upgrade or something removed by mistake, and lost with the disk. The recipes in
[deploy/](../../deploy/) give them a volume of their own. Copy them somewhere else as well: to a
bucket, as below, or another machine.

## A bucket

With `ACENTRIC_BACKUP_URL`, such as `s3://my-bucket/acentric`, each backup is copied to that
folder of a bucket once it is whole, and the bucket keeps as many of each kind as the server's
folder does. It is S3, or a store that speaks S3's API (Cloudflare R2, Backblaze B2, MinIO…) at
`AWS_ENDPOINT_URL_S3`.

The server reaches it as AWS's own tools do: a key in `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY`, a profile, a web identity (EKS' IRSA and Pod Identity), or a
container's or EC2 instance's role. `AWS_REGION` is the bucket's region. What it is given needs,
on that folder only, to list, put, get and delete objects.

A backup that could not be copied is one that failed. `GET /v1/backups` lists the bucket's
backups too, and whether the bucket is reached. Versioning on the bucket, with older versions
expiring after some days, keeps a backup a while after the server removed it.

`check-backup` and `restore` take one in the bucket by its URL:

```sh
acentric-server restore s3://my-bucket/acentric/acentric-2026-12-08T03-00-00Z-scheduled-0.0.1.tar
```

## Set through the API

How often, how many are kept, whether they are taken at all, and the bucket, may be set through
the API instead: `PUT /v1/backups/settings` (`{ enabled, everyMs, keep, bucket }`), by the owner
or a key with `ops:manage`. Once set, they are kept in the database and take the place of
`ACENTRIC_BACKUP_EVERY`, `ACENTRIC_BACKUP_KEEP` and `ACENTRIC_BACKUP_URL`, at once and after a
restart. `GET /v1/backups/settings` says which are in use. The folder is `ACENTRIC_BACKUP_DIR`'s
always.

A bucket set so (`{ url, endpoint?, region?, accessKeyId, secretAccessKey }`) is reached with
that key, in place of AWS's own variables. It is checked first: it is listed, and a small file is
written to it and removed; a bucket that is not reached is refused. Its secret is kept sealed with
`ACENTRIC_SECRET_KEY`, and is never read back: set it again with the same access key and no
secret, and the secret is kept.

**Keep the bucket's key somewhere other than the server too.** A backup is put back with the
server stopped, often after its disk was lost: `restore` from the bucket is given the key in
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, and does not read it from a database that is not
there.

## The key

A backup never has `ACENTRIC_SECRET_KEY` in it. Its manifest says which keys sealed what is in
it, by ID. **Keep the key somewhere other than the server and its backups**, such as a password
manager. A backup put back without it has everything else, and those do not open.

## The commands

The server's program, `acentric-server`, takes, checks and puts back a backup. Each is run where
the server is (in its container, for the image), with its settings, and writes to stdout or reads
from stdin with `-`:

```sh
acentric-server backup [file|-]                  # with the server running: a backup of this moment
acentric-server check-backup [file|-|s3://…]     # reads one through, and says whether it is whole
acentric-server restore [file|-|s3://…]          # with the server stopped: puts one back
```

- `backup` takes the database as it is at one moment, while the server goes on.
- `check-backup` checks the database and each image and file against what the backup says they
  are, and whether this server has the keys it needs (exit status `3` when it does not).
- `restore` unpacks and checks the whole backup before anything is changed. It refuses while a
  server runs on the data, and a backup of a newer version. What was in the folder is moved to
  `before-restore-<time>` in it, not removed. A backup whose keys this server was not given is
  refused, unless `--without-keys`, which puts back all else.

How each is run, for each recipe, is in its README: [compose](../../deploy/compose/),
[kubernetes](../../deploy/kubernetes/), [systemd](../../deploy/systemd/),
[terraform/aws](../../deploy/terraform/aws/).

## Snapshots of the disk

A snapshot of the whole volume at one moment, as a cloud's block volume snapshot is, is a backup
too: SQLite reads it back as it does a server that stopped without warning. A copy of the files
one at a time is not. The [AWS recipe](../../deploy/terraform/aws/) takes one of its data volume
every day.
