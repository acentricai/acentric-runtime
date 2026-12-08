# Versions

Acentric Runtime has one version for everything it is: the server and its image, the machine
program it hands out, and the agent SDK in this repository. They are released together, from a
tag `v<version>`, and the version is the tag's without its `v` (`v0.0.1` is `0.0.1`), as the
server, its image, its backups and its release's files name it.

## What a version promises

A version is `major.minor.patch`.

- **Before 1.0**, which is now, Acentric Runtime is alpha. A minor release (0.1 to 0.2) may
  change what the API takes and answers, what agents' code is given, and how the server is set
  up. Its notes say what changed and what to do. A patch release (0.1.0 to 0.1.1) fixes, and
  changes nothing that worked.
- **From 1.0**, a minor release only adds, and only a major release removes or changes.

Only the newest minor version is fixed.

## Images and programs

```sh
ghcr.io/acentricai/acentric-runtime:0.0.1     # this version, and never another
ghcr.io/acentricai/acentric-runtime:latest    # the newest release
ghcr.io/acentricai/acentric-runtime:nightly   # the newest nightly build
```

The image is built for linux/amd64 and linux/arm64. Run an exact version, or a digest, and change
it on purpose: don't run `latest` on a server whose data you keep, as a new minor version may need
something of you.

Each release on GitHub has the programs themselves, `acentric-server_<os>_<arch>` and
`acentric-machine_<os>_<arch>` for linux/amd64, linux/arm64 and darwin/arm64, and their
`SHA256SUMS.txt`.

## What an upgrade carries over

- **The database** moves forward when the new version first starts, and cannot be moved back: an
  older server refuses a database a newer one changed, and says so
  (`the database is at schema <n>, and this server knows <m>: it was made by a newer version`).
  So the new version backs it up first, before it changes it, into the backups' folder
  ([backups.md](backups.md)), and does not start if that fails.
- **Agents that were deployed** keep running. A release that changes the bundle protocol says so
  in its notes, and what to do.
- **Machines** keep working after the server is upgraded. Each takes the server's own build of
  the machine program with `POST /v1/machines/{machine}/upgrade`, or all that are online with
  `POST /v1/machines/upgrade`; a sandbox's template takes it when it is rebuilt.

The server says when there is a newer version: `GET /v1/updates` lists the releases at GitHub,
read every six hours (`?refresh=true` reads them again), with their notes
(`ACENTRIC_UPDATE_CHECK=off` asks nothing). Where an updater runs beside it, as Compose's recipe
can have one, `POST /v1/updates/request` asks for one, now or at a time
([deploy/compose](../../deploy/compose/README.md#asked-through-the-api)).

## From which version to which

- **To a newer patch of the same minor** (0.1.0 to 0.1.2): always.
- **To the next minor** (0.1 to 0.2): read its notes in [CHANGELOG.md](../../CHANGELOG.md) first:
  they say what to do before or after, when there is something.
- **Past a minor** (0.1 to 0.3): the database is moved forward any number of versions at once, as
  its changes are made in order. Go a minor at a time when the notes between say so.
- **Back:** to the version upgraded from, with the backup taken before it ([Going
  back](#going-back)).

## What an upgrade looks like

A new version that does not change the database starts as any start does. One that does:

1. writes `upgrading the database to <version>: the server answers once it has`, and from then
   holds its port, answering `/health` with `503` and `"upgrading": true`, but `/health/live`,
   which answers `200`;
2. backs the database up, and copies the backup to the bucket when there is one;
3. changes the database, and writes `acentric-server <version> listening`. From then `/health`
   answers `200` with the new version, and it is done.

The backup is most of the time it takes: the database and every image and file, read and written
once. When it fails, as when its disk is full, the database is not changed and the server does
not start: its log says why. Make room, and start it again.

What restarts the server asks `/health/live`, and what sends it requests asks `/health` (as
[deploy/](../../deploy/)'s recipes do), so a long upgrade is waited for, and not stopped in the
middle to start again.

## Going back

Stop the server, put back the backup taken before the upgrade (its name ends
`-before-upgrade-<new version>.tar`) with the version you had (`acentric-server restore`, see
[backups.md](backups.md)), and run that version. Going back without that backup is not possible
once the newer version has changed the database. `scripts/upgrade-test.sh` checks all of this,
from the last release to this commit and back.
