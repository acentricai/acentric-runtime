#!/bin/sh
# Runs this folder's server under systemd on this machine, as README.md has it installed, and
# checks that it starts, keeps what it was given, is started again by systemd when it dies,
# takes a backup beside it that is put back with it stopped, and stops:
#
#   sudo ACENTRIC_VERSION=test deploy/systemd/test.sh
#
# For a Linux machine with systemd and Docker, as root: it is what CI runs. The programs are
# those of the image ghcr.io/acentricai/acentric-runtime:$ACENTRIC_VERSION, which must be in
# Docker, as a release has them (or, with ACENTRIC_PROGRAMS, a folder laid out as the image is). It makes the user acentric, and writes /etc/acentric, the unit
# and the programs; it removes them at the end.

set -eu
here=$(cd "$(dirname "$0")" && pwd)
version=${ACENTRIC_VERSION:?the image version to test, such as 0.0.1}
image=ghcr.io/acentricai/acentric-runtime:$version
url=http://127.0.0.1:4000
key=$(openssl rand -hex 24)
step() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAILED: %s\n' "$*" >&2
  systemctl status acentric-server --no-pager >&2 || true
  journalctl -u acentric-server --no-pager -n 60 >&2 || true
  exit 1
}
cleanup() {
  systemctl stop acentric-server >/dev/null 2>&1 || true
  rm -f /etc/systemd/system/acentric-server.service
  systemctl daemon-reload || true
  rm -rf /etc/acentric /var/lib/acentric /var/lib/acentric-backups /usr/local/share/acentric \
    /usr/local/bin/acentric-server /usr/local/bin/workerd
  docker rm -f acentric-programs >/dev/null 2>&1 || true
}
trap cleanup EXIT

step "The programs, as a release has them, and the user the server runs as"
mkdir -p /usr/local/share/acentric
if [ -n "${ACENTRIC_PROGRAMS:-}" ]; then
  # A folder laid out as the image is, in place of the image: usr/local/{bin,share/acentric}.
  cp "$ACENTRIC_PROGRAMS/usr/local/bin/acentric-server" "$ACENTRIC_PROGRAMS/usr/local/bin/workerd" /usr/local/bin/
  cp -R "$ACENTRIC_PROGRAMS/usr/local/share/acentric/downloads" /usr/local/share/acentric/
else
  docker create --name acentric-programs "$image" > /dev/null
  docker cp acentric-programs:/usr/local/bin/acentric-server /usr/local/bin/acentric-server
  docker cp acentric-programs:/usr/local/bin/workerd /usr/local/bin/workerd
  docker cp acentric-programs:/usr/local/share/acentric/downloads /usr/local/share/acentric/downloads
  docker rm acentric-programs > /dev/null
fi
id acentric > /dev/null 2>&1 || useradd --system --home-dir /var/lib/acentric --shell /usr/sbin/nologin acentric
acentric-server version

step "Its settings and keys, as README.md has them made"
install -d -m 700 /etc/acentric
sed -e "s|^ACENTRIC_PUBLIC_URL=.*|ACENTRIC_PUBLIC_URL=$url|" "$here/acentric.env.example" > /etc/acentric/server.env
chmod 600 /etc/acentric/server.env
(umask 077 && openssl rand -hex 32 > /etc/acentric/secret-key && printf '%s\n' "$key" > /etc/acentric/admin-key)
install -m 644 "$here/acentric-server.service" /etc/systemd/system/acentric-server.service
systemctl daemon-reload
systemctl start acentric-server

up() {
  for attempt in $(seq 1 90); do
    curl --fail --silent --output /dev/null "$url/health" && return 0
    sleep 1
  done
  fail "no answer at $url/health"
}
get() { curl --fail --silent --show-error -H "authorization: Bearer $key" "$@"; }
up
health=$(get "$url/health")
echo "$health"
echo "$health" | grep -q '"version"' || fail "it says no version"

step "Its keys are systemd's credentials, not settings of its environment"
pid=$(systemctl show -p MainPID --value acentric-server)
if tr '\0' '\n' < "/proc/$pid/environ" | grep -q '^ACENTRIC_SECRET_KEY=\|^ACENTRIC_ADMIN_KEY='; then
  fail "a key is in the server's environment"
fi
[ "$(stat -c %U /var/lib/acentric)" = acentric ] || fail "its data is not the user acentric's"
echo "neither is in its environment, and its data is acentric's"

step "It hands out the machine program"
case "$(uname -m)" in x86_64) arch=amd64 ;; aarch64 | arm64) arch=arm64 ;; *) fail "no machine program for $(uname -m)" ;; esac
curl --fail --silent --output /dev/null "$url/downloads/machine/linux/$arch/acentric-machine" || fail "no machine program"
echo "linux/$arch is there"

step "It dies, and systemd starts it again, with what it kept"
name="kept-$(date +%s)"
get -H 'content-type: application/json' -d "{\"name\":\"$name\"}" "$url/v1/machines" > /dev/null
kill -9 "$pid"
sleep 4
up
get "$url/v1/machines" | grep -q "\"$name\"" || fail "the machine $name is gone"
[ "$(systemctl show -p MainPID --value acentric-server)" != "$pid" ] || fail "it was not started again"
echo "it is running again, and has $name"

step "Its own backups go in /var/lib/acentric-backups"
taken=$(get -X POST "$url/v1/backups" | python3 -c 'import json,sys; print(json.load(sys.stdin)["name"])')
[ -f "/var/lib/acentric-backups/$taken" ] || fail "$taken is not in /var/lib/acentric-backups"
echo "$taken is there"

step "A backup taken beside it, and put back with it stopped"
backup=$(mktemp)
ACENTRIC_DATA=/var/lib/acentric ACENTRIC_SECRET_KEY_FILE=/etc/acentric/secret-key acentric-server backup - > "$backup"
get -H 'content-type: application/json' -d '{"name":"after-backup"}' "$url/v1/machines" > /dev/null
systemctl stop acentric-server
ACENTRIC_DATA=/var/lib/acentric ACENTRIC_SECRET_KEY_FILE=/etc/acentric/secret-key acentric-server restore - < "$backup"
chown -R acentric:acentric /var/lib/acentric
systemctl start acentric-server
up
machines=$(get "$url/v1/machines")
echo "$machines" | grep -q "\"$name\"" || fail "what was backed up is not there"
if echo "$machines" | grep -q '"after-backup"'; then fail "what came after the backup is still there"; fi
echo "put back: what was backed up is there, and what came after is not"
rm -f "$backup"

step "It stops within its minute"
started=$(date +%s)
systemctl stop acentric-server
[ $(($(date +%s) - started)) -lt 60 ] || fail "it took its whole minute to stop"
systemctl is-active --quiet acentric-server && fail "it is still running"
echo "stopped"

step "Passed"
