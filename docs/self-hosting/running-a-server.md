# Running a server

The server is one program, `acentric-server`, static, for Linux and macOS, and one image,
`ghcr.io/acentricai/acentric-runtime`, for linux/amd64 and linux/arm64 with workerd in it. It is
the API, the engine and the machine program it hands out, in one process, on one SQLite database
(or Postgres).

## To try it

```sh
docker run -p 4000:4000 -v acentric-data:/var/lib/acentric \
  -e ACENTRIC_SECRET_KEY=<32 bytes, as 64 hex characters> \
  ghcr.io/acentricai/acentric-runtime:0.0.1
```

[The quickstart](../guides/quickstart.md) goes from there to an agent you can talk to.

## To run one whose data you keep

[deploy/](../../deploy/README.md) is the guide, with a recipe for each way of running it, each
tested in CI as it is written:

| Recipe                                                | For                                                          |
| ----------------------------------------------------- | ------------------------------------------------------------ |
| [compose](../../deploy/compose/README.md)             | One machine with Docker, behind Caddy. The quickest.         |
| [kubernetes](../../deploy/kubernetes/README.md)       | A Kubernetes cluster, behind a Gateway or an Ingress.        |
| [systemd](../../deploy/systemd/README.md)             | A Linux machine, the release's programs run by systemd.      |
| [terraform/aws](../../deploy/terraform/aws/README.md) | One EC2 instance, with snapshots and backups in S3.          |

A server is one process, not a cluster. One that outgrows its machine is given a larger one
([limits](limits.md)).

## What it needs

- **A secrets key**, `ACENTRIC_SECRET_KEY`: 32 random bytes (`openssl rand -hex 32`). Agents'
  secrets, model accounts' keys and actors' variables are sealed with it. Without it, the server
  keeps none of those. Keep a copy somewhere other than the server: without it, the secrets in a
  backup do not open. [Secrets](secrets.md) says how to change it.
- **A public URL**, `ACENTRIC_PUBLIC_URL`, with HTTPS in front: where people and machines reach
  it, which the install script it hands out has in it.
- **A disk** for its data (`ACENTRIC_DATA`, `/var/lib/acentric` in the image): the database, and
  the images and files of conversations beside it. A local disk or a block volume, never a
  network file system.
- **Video decoding** uses `ffmpeg` and `ffprobe` on the server. The image includes both.
  For a standalone binary, install FFmpeg on the service's `PATH` to enable video reads.
  The server writes a temporary private copy of the recording during each read and removes
  it when the read finishes. Keep the decoder updated and allow room for temporary files.
  When decoding is unavailable the model receives a diagnostic.
- **workerd**, which agents' code runs in: the image has it, and a server without it does not
  start.

The secrets key and the admin key can be given as files instead (`ACENTRIC_SECRET_KEY_FILE`,
`ACENTRIC_ADMIN_KEY_FILE`), as the recipes do. Every setting is in [settings](settings.md).

## The first start

- With no admin key, it makes one that may do everything, and writes it to `first-admin-key` in
  its data, not to its log. Copy it, and remove the file.
- While it has no owner, it writes a setup token to its log (`setup_token`). `POST /v1/setup`
  with it, an email and a password makes the owner: see
  [The owner and API keys](owner-and-keys.md).

Then add model accounts: [Model accounts](model-accounts.md).

## While it runs

| Topic                                | What it covers                                                     |
| ------------------------------------ | ------------------------------------------------------------------ |
| [Backups](backups.md)                | The daily backup, the one before an upgrade, and putting one back. |
| [Versions and upgrades](versions.md) | What a version promises, upgrading and going back.                 |
| [Data](data.md)                      | What the server keeps, and for how long.                           |
| [Limits](limits.md)                  | What holds one server back, and how large a machine to give it.    |
| [Secrets](secrets.md)                | The secrets key and the admin key, and changing them.              |
| [Sandboxes](sandboxes.md)            | Machines the server makes itself, at Boat.                         |
| [Settings](settings.md)              | Every setting.                                                     |

Do not copy its data while the server runs: take a backup instead.
