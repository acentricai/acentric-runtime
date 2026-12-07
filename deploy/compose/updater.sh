#!/bin/sh
# Acentric updater sidecar: watches /updates/request written by acentric-server,
# publishes /updates/alive & /updates/status heartbeats, and rolls forward/back via Docker Compose.
set -u

dir=/updates
recipe=/recipe
image=ghcr.io/acentricai/acentric-runtime
poll=${ACENTRIC_UPDATER_POLL:-5}
wait=${ACENTRIC_UPDATER_WAIT:-600}

mkdir -p "$dir"
chmod 755 "$dir"

self=$(hostname)
project=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$self" 2>/dev/null || true)
there=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/recipe"}}{{.Source}}{{end}}{{end}}' "$self" 2>/dev/null || true)
if [ -z "$project" ] || [ -z "$there" ]; then
  echo "updater: must be started via deploy/compose/docker-compose.yml" >&2
  exit 1
fi
compose() { docker compose --project-name "$project" --project-directory "$there" "$@"; }

say() {
  printf 'id=%s\nstate=%s\nversion=%s\nat=%s\nerror=%s\nchanged=%s\n' \
    "$1" "$2" "$3" "$4" "$5" "$(date +%s)" > "$dir/.status"
  chmod 644 "$dir/.status"
  mv "$dir/.status" "$dir/status"
}

asked() { sed -n "s/^$1=//p" "$dir/request" 2>/dev/null | head -n 1; }

(
  while :; do
    date +%s > "$dir/.alive" && chmod 644 "$dir/.alive" && mv "$dir/.alive" "$dir/alive"
    sleep "$poll"
  done
) &

handled=''
say '' idle '' 0 ''

while :; do
  if [ ! -f "$dir/request" ]; then
    sleep "$poll"
    continue
  fi
  id=$(asked id)
  if [ "$handled" = "$id" ]; then
    rm -f "$dir/request"
    sleep "$poll"
    continue
  fi
  version=$(asked version)
  at=$(asked at)
  if [ -n "$at" ] && [ "$at" -gt "$(date +%s)" ] 2>/dev/null; then
    say "$id" waiting "$version" "$at" ''
    sleep "$poll"
    continue
  fi
  say "$id" downloading "$version" 0 ''
  if ! docker pull "$image:$version" >/dev/null 2>&1; then
    say "$id" failed "$version" 0 "failed to pull $image:$version"
    handled=$id
    continue
  fi
  say "$id" updating "$version" 0 ''
  if grep -q '^ACENTRIC_VERSION=' "$recipe/.env" 2>/dev/null; then
    sed -i "s/^ACENTRIC_VERSION=.*/ACENTRIC_VERSION=$version/" "$recipe/.env"
  else
    printf 'ACENTRIC_VERSION=%s\n' "$version" >> "$recipe/.env"
  fi
  if compose up --detach --wait --wait-timeout "$wait" server >/dev/null 2>&1; then
    say "$id" done "$version" 0 ''
  else
    say "$id" failed "$version" 0 "server failed health check after update"
  fi
  handled=$id
  rm -f "$dir/request"
  sleep "$poll"
done
