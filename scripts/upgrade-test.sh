#!/bin/sh
# An upgrade, as people make one: the server of the last release, from GHCR, on a volume of data,
# filled through its API and with that release's machine program; then this version's image on
# the same data; then back again, by the backup the new version took before it changed the
# database.
#
#   NEW=ghcr.io/acentricai/acentric-runtime:test scripts/upgrade-test.sh
#   OLD=0.0.1 NEW=… scripts/upgrade-test.sh          # from another release
#
# OLD_REVISION is the git revision whose agent SDK the old server is given, v$OLD unless set.
#
# The last release is the newest tag v* that is not on this commit; with none, there is nothing
# to upgrade from, and it says so and passes. It needs Docker, curl, git (with the tags), openssl
# and python3, and Linux or macOS for the machine program. CI runs it on main.

set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
new=${NEW:?the image to upgrade to, such as ghcr.io/acentricai/acentric-runtime:test}
if [ -z "${OLD:-}" ]; then
  head=$(git -C "$root" rev-parse HEAD)
  for tag in $(git -C "$root" tag --list 'v*.*.*' --sort=-v:refname); do
    [ "$(git -C "$root" rev-list -n 1 "$tag")" = "$head" ] && continue
    OLD=${tag#v}
    break
  done
fi
if [ -z "${OLD:-}" ]; then
  echo "There is no release before this commit to upgrade from: nothing to test."
  exit 0
fi
old=$OLD
image_old=ghcr.io/acentricai/acentric-runtime:$old
port=${PORT:-4790}
url="http://127.0.0.1:$port"
work=${WORK:-${TMPDIR:-/tmp}/acentric-upgrade-test}
name=acentric-upgrade-test
volume=acentric-upgrade-test-data
key=$(openssl rand -hex 24)
rm -rf "$work"
mkdir -p "$work/keys"
# The keys as files, readable by the server's user in its image.
openssl rand -hex 32 > "$work/keys/secret-key"
printf '%s\n' "$key" > "$work/keys/admin-key"
chmod 755 "$work/keys" && chmod 644 "$work/keys/secret-key" "$work/keys/admin-key"
docker volume rm "$volume" > /dev/null 2>&1 || true

step() { printf '\n== %s\n' "$*"; }
daemon=''
fail() {
  printf 'FAILED: %s\n' "$*" >&2
  docker logs --tail 40 "$name" >&2 2>/dev/null || true
  exit 1
}
cleanup() {
  [ -n "$daemon" ] && kill "$daemon" 2>/dev/null || true
  docker stop --time 60 "$name" > /dev/null 2>&1 || true
  docker volume rm "$volume" > /dev/null 2>&1 || true
}
trap cleanup EXIT

# A container of `$1` on the data, with the keys, running what follows it (serve, when nothing).
on_data() {
  image=$1
  shift
  docker run --rm --volume "$volume:/var/lib/acentric" \
    --volume "$work/keys:/run/secrets/acentric:ro" \
    --env ACENTRIC_SECRET_KEY_FILE=/run/secrets/acentric/secret-key \
    --env ACENTRIC_ADMIN_KEY_FILE=/run/secrets/acentric/admin-key "$image" "$@"
}
# The server of `$1`, on the data, in the background.
serve() {
  docker run --detach --rm --name "$name" --publish "127.0.0.1:$port:4000" \
    --volume "$volume:/var/lib/acentric" --volume "$work/keys:/run/secrets/acentric:ro" \
    --env ACENTRIC_SECRET_KEY_FILE=/run/secrets/acentric/secret-key \
    --env ACENTRIC_ADMIN_KEY_FILE=/run/secrets/acentric/admin-key \
    --env ACENTRIC_PUBLIC_URL="$url" \
    --env ACENTRIC_ANTHROPIC_API_URL=http://127.0.0.1:9998 "$1" > /dev/null
  for attempt in $(seq 1 120); do
    health=$(curl --silent --fail "$url/health" 2>/dev/null) && break
    [ "$attempt" = 120 ] && fail "$1 did not answer at $url/health"
    sleep 1
  done
  echo "$health"
}
stop() { docker stop --time 60 "$name" > /dev/null; }
api() { curl --silent --show-error --fail -H "authorization: Bearer $key" "$@"; }
field() { python3 -c "import json,sys; v=json.load(sys.stdin)$1; print(json.dumps(v) if isinstance(v,(dict,list,bool)) or v is None else v)"; }
lines() { python3 -c "import json,sys; d=json.load(sys.stdin); print('\n'.join($1))"; }
# What is kept, as the API says it: the same before and after.
kept() {
  {
    api "$url/v1/agents" | lines '[a["id"] + " " + a["name"] for a in d["items"]]'
    api "$url/v1/accounts" | lines '[a["id"] + " " + a["name"] for a in d["items"]]'
    api "$url/v1/actors?agent=$agent" | lines '[a["id"] for a in d["items"]]'
    api "$url/v1/agents/$agent/secrets" | lines '[s["name"] for s in d["items"]]'
    api "$url/v1/machines" | lines '[m["id"] + " " + m["name"] for m in d["items"]]'
    api "$url/v1/keys" | lines '[k["id"] for k in d["items"]]'
  } | sort
}
# An agent deployed with the agent SDK of `$1` (a git revision).
deploy() {
  git -C "$root" show "$1:sdk/agent/index.js" | python3 -c '
import json, sys
sdk = sys.stdin.read().replace("export ", "")
code = sdk + """
export default new Agent({
  providers: [{ id: "anthropic" }],
  instructions: "An upgrade keeps it.",
  tools: {},
});
"""
print(json.dumps({"agent": "hello", "code": code, "manifest": {"protocol": 1}}))
' > "$work/deploy.json"
  api -H 'content-type: application/json' --data @"$work/deploy.json" "$url/v1/deployments" > /dev/null
}

step "$old, from GHCR, on new data"
docker image inspect "$image_old" > /dev/null 2>&1 || docker pull --quiet "$image_old" > /dev/null
serve "$image_old"

step "Filled through $old's API, and with its machine program"
deploy "${OLD_REVISION:-v$old}"
agent=$(api "$url/v1/agents?name=hello" | field "['items'][0]['id']")
# Anthropic's API is a stand-in in the server's container, which takes any key: an actor is
# made with a model account, whose key is checked when it is added, and no model is called.
docker exec -d "$name" node -e "$(cat "$root/deploy/anthropic-stand-in.js")"
for attempt in $(seq 1 10); do
  api -H 'content-type: application/json' \
    -d '{"provider":"anthropic","name":"main","apiKey":"a-key-for-the-stand-in","default":true}' \
    "$url/v1/accounts" > /dev/null 2>&1 && break
  [ "$attempt" = 10 ] && fail "no model account was added"
  sleep 1
done
api -H 'content-type: application/json' \
  -d '{"model":{"provider":"anthropic","id":"claude-opus-5-5","reasoning":"medium"}}' \
  "$url/v1/agents/$agent/actors" > /dev/null
api -X PUT -H 'content-type: application/json' -d '{"value":"sealed by the release"}' \
  "$url/v1/agents/$agent/secrets/HELLO_KEY" > /dev/null
api -H 'content-type: application/json' \
  -d '{"name":"for CI","scope":{"kind":"engine"},"permissions":["agents:deploy"]}' "$url/v1/keys" > /dev/null
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) system=linux/amd64 ;;
  Linux-aarch64 | Linux-arm64) system=linux/arm64 ;;
  Darwin-arm64) system=darwin/arm64 ;;
  *) fail "no machine program for $(uname -s) $(uname -m)" ;;
esac
api -o "$work/acentric-machine" "$url/downloads/machine/$system/acentric-machine"
chmod +x "$work/acentric-machine"
made=$(api -H 'content-type: application/json' -d '{"name":"build-box","agents":"*"}' "$url/v1/machines")
machine=$(echo "$made" | field "['machine']['id']")
"$work/acentric-machine" enrol --state-dir "$work/machine" --server "$url" --id "$machine" --token "$(echo "$made" | field "['token']")"
ACENTRIC_MACHINE_SHELL=none "$work/acentric-machine" connect --foreground --state-dir "$work/machine" > "$work/daemon.log" 2>&1 &
daemon=$!
online() { [ "$(api "$url/v1/machines/$machine" 2>/dev/null | field "['online']" 2>/dev/null)" = true ]; }
for attempt in $(seq 1 60); do
  online && break
  [ "$attempt" = 60 ] && { cat "$work/daemon.log" >&2; fail "$old's daemon did not come online"; }
  sleep 1
done
before=$(kept)
echo "$before" | sed 's/^/  /'

step "Upgraded to $new, on the same data"
stop
serve "$new"
[ "$(kept)" = "$before" ] || { printf 'before:\n%s\nafter:\n%s\n' "$before" "$(kept)"; fail "what was kept is not as it was"; }
echo "what was kept is as it was"
backups=$(api "$url/v1/backups")
dir=$(echo "$backups" | field "['dir']")
upgraded=$(echo "$backups" | lines '[b["name"] for b in d["items"] if b["kind"] == "before-upgrade"]')
if [ -n "$upgraded" ]; then
  echo "the database was changed, and backed up first, as $upgraded"
else
  echo "the same database, and no backup before it"
fi
for attempt in $(seq 1 60); do
  online && break
  [ "$attempt" = 60 ] && { tail -20 "$work/daemon.log" >&2; fail "$old's daemon did not connect to $new"; }
  sleep 1
done
echo "$old's daemon is connected"
deploy HEAD || fail "this version's agent SDK does not deploy to $new"
echo "an agent deploys"
# What is done after the upgrade, which going back takes back.
api -H 'content-type: application/json' -d '{"name":"after-upgrade"}' "$url/v1/machines" > /dev/null

step "Back to $old"
stop
kill "$daemon" 2>/dev/null || true
daemon=''
if [ -n "$upgraded" ]; then
  # Not on what the newer version changed: it is refused, and left as it is.
  if on_data "$image_old" > "$work/refused.log" 2>&1; then
    fail "$old started on a database $new changed"
  fi
  grep -q 'made by a newer version' "$work/refused.log" || { cat "$work/refused.log" >&2; fail "$old did not say why"; }
  echo "$old refuses the changed database: $(grep -o 'the database is at[^"]*' "$work/refused.log" | head -1)"
  on_data "$image_old" restore "$dir/$upgraded"
fi
serve "$image_old"
after=$(kept)
if [ -n "$upgraded" ]; then
  [ "$after" = "$before" ] || { printf 'before:\n%s\nback:\n%s\n' "$before" "$after"; fail "going back is not as it was before"; }
  echo "as it was before the upgrade"
else
  echo "$after" | grep -q 'after-upgrade' || fail "$old does not have what $new kept"
  echo "$old opens what $new kept"
fi

step "Passed: $old to $new and back"
