# Boat

[Boat](https://boat.dev) makes cloud sandboxes. Its adapter is
`internal/machine/sandbox/boat.go`, and it is the only sandbox provider the server has: local
Docker is not shipped.

<!-- values -->
| Field | Value |
| --- | --- |
| `id` | `boat` |
| `name` | Boat |
| `idle` | `provider` |
| `defaultSize` | `default` |

| Size | Name | vCPU | Memory | Disk |
| --- | --- | --- | --- | --- |
| `small` | Small | 2 | 4 GB | not said |
| `default` | Default | 4 | 8 GB | not said |
| `large` | Large | 8 | 16 GB | not said |
| `xlarge` | XLarge | 16 | 32 GB | not said |
<!-- /values -->

## Its API

### An account is checked with `GET /me`

With `Authorization: Bearer <apiKey>`. Who it is is `user.email`, or `user.login`. A `401` is a
key Boat refuses. An account's `config` may say `baseUrl`, for Boat at another address.

### A sandbox is made with `POST /sandboxes`

With `from` (its template's saved disk), `type` (its size), `name` (`acentric <name>`),
`ttlSeconds` (its idle time), `labels`, `files: [{ path: "/home/user/.acentric-provision.json",
content }]` (what its machine program enrols with), and an `idempotency-key` header, the machine's
ID.

### Boat's states are the engine's

| Boat | Engine |
| --- | --- |
| `init`, `provisioning`, `provisioned`, `cloning` | `starting` |
| `ready`, `idle`, `running` | `running` |
| `archiving` | `stopping` |
| `archived` | `stopped` |
| `error` | `error` |
| `cancelled`, or `404` | `gone` |

### Boat stops a sandbox itself

Its idle is the provider's: a sandbox's `ttlSeconds` is put off with
`PATCH /sandboxes/{id}` (`{ ttlSeconds }`). One that sleeps is started with
`POST /sandboxes/{id}/resume` (`{ ttlSeconds }`): `sandbox_resuming` is taken as started, and
`sandbox_stopping` as busy, to be asked again. A sandbox is deleted with `DELETE /sandboxes/{id}`
and `x-ascii-confirm-delete: <id>`; a `404` is deleted already.

### Sandboxes are found by label a page at a time

`GET /sandboxes?label=<key>=<value>&limit=200`, following `pageInfo.nextCursor` while `hasMore`,
for at most 50 pages.

## Its templates

### A template is built on a sandbox of Boat's own, and saved

1. A `small` builder sandbox is made (`noEnv: true`), with the template's labels.
2. The template's script, if it has one, runs detached, its output followed.
3. Its CPU is found with `uname -m` (`amd64` or `arm64`), and the server's Linux machine program
   for it is uploaded through `POST /sandboxes/{id}/files/upload-url` and `PUT <url>`.
4. `/usr/local/bin/acentric-machine`, `/usr/local/lib/acentric/boot` and
   `/etc/systemd/system/acentric-machine.service` are put in. `acentric-machine --version` is
   checked to run, `~/.acentric-machine` to be absent, any `~/.acentric-provision.json` is removed,
   and the disk is synced.
5. The disk is saved with `POST /saved-snapshots`, and `GET /saved-snapshots/{name}` is asked
   until it is `ready`.
6. The builder is deleted, whether or not the build succeeded.

A template is deleted with `DELETE /saved-snapshots/{name}`; a `404` is deleted already.

### A sandbox boots into its machine program

The boot script (`deploy/sandbox/boot`, run by `deploy/sandbox/acentric-machine.service`,
`Restart=on-failure`) waits up to 60 s for `~/.acentric-machine/identity.json` or
`~/.acentric-provision.json`, runs `acentric-machine provision` when it has not enrolled, and then
`exec acentric-machine connect --foreground`. A sandbox started again from its disk connects as
what it enrolled as. The two files are kept the same as the code's (`sandbox.BoatBootScript`,
`sandbox.BoatSystemdUnit`).
