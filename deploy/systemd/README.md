# systemd

The server as a systemd service: the static `acentric-server` program, run as the user
`acentric`, with [workerd](https://github.com/cloudflare/workerd) beside it for agents' code. It
listens on `127.0.0.1:4000` only, for a proxy on the same machine to end HTTPS in front of it.

## What it needs

- A Linux machine with systemd 250 or newer (for `LoadCredential`), on `amd64` or `arm64`: 2 CPUs
  and 4 GB to start, and a disk for what the server keeps.
- A name, such as `engine.example.com`, that points at the machine, and a proxy in front of it
  that ends HTTPS: [Caddy](https://caddyserver.com) with `Caddyfile` here, or another (below).

## Installing it

The programs, from the release of the version you run (`<arch>` is `amd64` or `arm64`), and the
machine programs the server hands out to machines:

```sh
version=0.0.1 arch=amd64
release=https://github.com/acentricai/acentric-runtime/releases/download/v$version
sudo curl -fsSL -o /usr/local/bin/acentric-server "$release/acentric-server_linux_$arch"
for target in linux_amd64 linux_arm64 darwin_arm64; do
  sudo install -d "/usr/local/share/acentric/downloads/${target%_*}/${target#*_}"
  sudo curl -fsSL -o "/usr/local/share/acentric/downloads/${target%_*}/${target#*_}/acentric-machine" \
    "$release/acentric-machine_$target"
done
sudo chmod 755 /usr/local/bin/acentric-server /usr/local/share/acentric/downloads/*/*/acentric-machine
```

Check them against the release's `SHA256SUMS.txt`. Then workerd, at the version the server is
built for (`1.20261110.1`), from npm's registry: `workerd-linux-64` for `amd64`,
`workerd-linux-arm64` for `arm64`.

```sh
package=workerd-linux-64
curl -fsSL "https://registry.npmjs.org/@cloudflare/$package/-/$package-1.20261110.1.tgz" \
  | sudo tar -xz -C /usr/local/bin --strip-components=2 package/bin/workerd
```

The user it runs as, this folder's files, and the keys:

```sh
sudo useradd --system --home-dir /var/lib/acentric --shell /usr/sbin/nologin acentric
sudo install -d -m 700 /etc/acentric
sudo install -m 600 acentric.env.example /etc/acentric/server.env   # then put the address in it
sudo sh -c 'umask 077; openssl rand -hex 32 > /etc/acentric/secret-key'   # keep a copy elsewhere
sudo sh -c 'umask 077; openssl rand -hex 24 > /etc/acentric/admin-key'    # the API key that may do everything
sudo install -m 644 acentric-server.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now acentric-server
```

The keys are files only root reads, which systemd gives the service alone as its credentials:
not settings of its environment, which more can see. What the server keeps is in
`/var/lib/acentric`, and its own backups in `/var/lib/acentric-backups`, each the user
`acentric`'s alone. The setup token, which makes the owner (`POST /v1/setup`), is in
`journalctl -u acentric-server`; the API takes the key in `/etc/acentric/admin-key` as a bearer.

## In front of it

Caddy on the same machine, with `Caddyfile` here and the server's name in its first line, gets
and renews the HTTPS certificate. Another proxy must pass WebSockets, not buffer responses,
leave quiet connections open for an hour, and take a request of 40 MB.

## Backups

The server backs itself up every day, and before an upgrade, into `/var/lib/acentric-backups`
([backups.md](../../docs/self-hosting/backups.md)): mount another disk there for them to survive
losing the data's. With `ACENTRIC_BACKUP_URL` and what reaches the bucket in
`/etc/acentric/server.env`, each is copied to a bucket as well. A backup to copy elsewhere,
taken beside the running server:

```sh
sudo env ACENTRIC_DATA=/var/lib/acentric ACENTRIC_SECRET_KEY_FILE=/etc/acentric/secret-key \
  acentric-server backup - > "acentric-$(date -u +%F).tar"
```

To put one back, with the service stopped (or by its `s3://` URL in place of `- < file`):

```sh
sudo systemctl stop acentric-server
sudo env ACENTRIC_DATA=/var/lib/acentric ACENTRIC_SECRET_KEY_FILE=/etc/acentric/secret-key \
  acentric-server restore - < acentric-2026-12-08.tar
sudo chown -R acentric:acentric /var/lib/acentric
sudo systemctl start acentric-server
```

What was there is kept in `/var/lib/acentric/before-restore-<time>`.

## Upgrading

Read the new version's notes in [CHANGELOG.md](../../CHANGELOG.md). When they say this recipe
changed, install its files from its tag again, keeping `/etc/acentric`. Then install the new
version's programs as above, and:

```sh
sudo systemctl restart acentric-server
sudo journalctl -u acentric-server -f
```

A version that changes the database backs it up first, then changes it: its log says each, and
the server answers 503 meanwhile. It is done at `acentric-server <version> listening`, when
`curl -s 127.0.0.1:4000/health` answers `"ok":true` with the new version.

To go back, put back the backup it took before it changed the database, with the version you
had: its name ends `-before-upgrade-<new version>.tar`, in `/var/lib/acentric-backups`. Install
the programs of the version you had, and put it back as above, with its path after `restore` in
place of `- < file`. The version you had does not start on the changed database, and says so.

## Tested

`test.sh` installs the programs of an image as a release has them, runs the server as this
folder has it, and checks that it starts with its keys as credentials, hands out the machine
program, is started again by systemd when it dies with what it kept, takes its backups into their
folder, takes one beside it that is put back with it stopped, and stops. CI runs it.
