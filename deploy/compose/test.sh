#!/bin/sh
# Brings this recipe up on this machine, as it is, with Caddy's own certificate for localhost,
# and checks what a server behind it is used for, through Caddy:
#
#   ACENTRIC_VERSION=0.0.1 deploy/compose/test.sh     # an image of GHCR's
#   ACENTRIC_VERSION=test deploy/compose/test.sh      # ghcr.io/acentricai/acentric-runtime:test,
#                                                     # tagged from a build of this repository
#
# It needs Docker with Compose, curl, openssl and python3. It stops what it started, and leaves
# Docker's volumes of the test project (acentric-recipe-test_*) for another run.

set -eu
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
version=${ACENTRIC_VERSION:?the image version to test, such as 0.0.1}
http_port=${HTTP_PORT:-8080}
https_port=${HTTPS_PORT:-8443}
url="https://localhost:$https_port"
work=${WORK:-${TMPDIR:-/tmp}/acentric-recipe-test}
project=acentric-recipe-test
mkdir -p "$work"
cp "$here/docker-compose.yml" "$here/Caddyfile" "$here/updater.sh" "$work/"
# The image as it is, never one built here or pulled over it. Anthropic's API is a stand-in in
# the server's container, which takes any key: an actor is made with a model account, whose key
# is checked when it is added, and no model is called.
printf 'services:\n  server:\n    pull_policy: never\n    environment:\n      ACENTRIC_ANTHROPIC_API_URL: http://127.0.0.1:9998\n' \
  > "$work/docker-compose.override.yml"

# The settings of a test server, from the recipe's example, as its README has them made.
sed -e "s|^ACENTRIC_PUBLIC_URL=.*|ACENTRIC_PUBLIC_URL=$url|" \
  -e "s|^ACENTRIC_VERSION=.*|ACENTRIC_VERSION=$version|" \
  "$here/.env.example" > "$work/.env"
printf 'ACENTRIC_HTTP_PORT=%s\nACENTRIC_HTTPS_PORT=%s\n' "$http_port" "$https_port" >> "$work/.env"
# Its keys, made once and kept with its volumes, which have what they sealed.
if [ ! -d "$work/secrets" ]; then
  install -d -m 700 "$work/secrets"
  openssl rand -hex 32 > "$work/secrets/secret-key"
  openssl rand -hex 24 > "$work/secrets/admin-key"
fi
chmod 644 "$work/secrets/secret-key" "$work/secrets/admin-key"
key=$(cat "$work/secrets/admin-key")
# The test's own names, as its volumes are kept from one run to the next.
run=$(date +%s)
compose() { docker compose -p "$project" --project-directory "$work" "$@"; }
step() { printf '\n== %s\n' "$*"; }
fail() { printf 'FAILED: %s\n' "$*" >&2; compose logs --tail 40 >&2 || true; exit 1; }
field() { python3 -c "import json,sys; v=json.load(sys.stdin)$1; print(json.dumps(v) if isinstance(v,(dict,list,bool)) or v is None else v)"; }
daemon=''
# A store that speaks S3's API, for the bucket backups are copied to: started near the end.
s3="$project-s3"
trap '[ -n "$daemon" ] && kill "$daemon" 2>/dev/null; docker stop "$s3" >/dev/null 2>&1; compose down >/dev/null 2>&1 || true' EXIT

step "Up, with the server healthy before Caddy starts"
compose up --detach --wait --wait-timeout 180 || fail "it did not come up"

step "Its keys are files, not settings of its environment"
if compose exec -T server env | grep -q '^ACENTRIC_SECRET_KEY=\|^ACENTRIC_ADMIN_KEY='; then
  fail "a key is in the server's environment"
fi
if docker inspect "$(compose ps -q server)" | grep -q "$key"; then
  fail "the admin key is in what docker inspect shows"
fi
echo "neither is in the environment, nor in what docker inspect shows"

step "Caddy's own root certificate, which its certificate for localhost is signed by"
for attempt in $(seq 1 30); do
  compose cp caddy:/data/caddy/pki/authorities/local/root.crt "$work/root.crt" >/dev/null 2>&1 && break
  [ "$attempt" = 30 ] && fail "Caddy made no certificate"
  sleep 1
done
get() { curl --fail --silent --show-error --cacert "$work/root.crt" -H "authorization: Bearer $key" "$@"; }

step "HTTPS, to the server's version"
for attempt in $(seq 1 30); do
  health=$(get "$url/health" 2>/dev/null) && break
  [ "$attempt" = 30 ] && fail "no answer at $url/health"
  sleep 1
done
echo "$health"
echo "$health" | grep -q '"ok":true' || fail "the server is not up"

step "Plain HTTP is sent to HTTPS"
location=$(curl --silent --output /dev/null --write-out '%{redirect_url}' "http://localhost:$http_port/health")
echo "$location"
case "$location" in https://localhost*) ;; *) fail "http is not sent to https" ;; esac

step "The server's own port is on no port of this machine"
if curl --silent --max-time 3 --output /dev/null http://localhost:4000/health; then
  fail "the server is reached without Caddy"
fi
echo "not reached"

step "The machine program's install script has the address people reach the server at"
get "$url/install.sh" | grep -q "$url" || fail "install.sh has another address"
echo "install.sh has $url"

step "An agent, deployed with the admin key"
python3 - "$root/sdk/agent/index.js" > "$work/deploy.json" <<'PY'
import json, sys
sdk = open(sys.argv[1]).read().replace("export ", "")
code = sdk + """
export default new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'A recipe works.',
  tools: {},
});
"""
print(json.dumps({"agent": "hello", "code": code, "manifest": {"protocol": 1}}))
PY
agent=$(get -H 'content-type: application/json' --data @"$work/deploy.json" "$url/v1/deployments" | field "['agent']['id']")
echo "agent $agent"

step "A model account, its key taken by the stand-in for Anthropic's API"
compose exec -d -T server node -e "$(cat "$here/../anthropic-stand-in.js")"
for attempt in $(seq 1 10); do
  get -H 'content-type: application/json' \
    -d "{\"provider\":\"anthropic\",\"name\":\"test-$run\",\"apiKey\":\"a-key-for-the-stand-in\",\"default\":true}" \
    "$url/v1/accounts" > /dev/null 2>&1 && break
  [ "$attempt" = 10 ] && fail "no model account was added"
  sleep 1
done
echo "test-$run is Anthropic's default"

step "An actor, and its events as they come through Caddy"
actor=$(get -H 'content-type: application/json' \
  -d '{"model":{"provider":"anthropic","id":"claude-opus-5-5","reasoning":"medium"}}' \
  "$url/v1/agents/$agent/actors" | field "['actor']['id']")
echo "actor $actor"
# The stream is held open while the actor is archived: what Caddy let through at once is read.
curl --silent --no-buffer --max-time 6 --cacert "$work/root.crt" -H "authorization: Bearer $key" \
  "$url/v1/actors/$actor/events" > "$work/events.txt" &
stream=$!
sleep 2
get -X POST "$url/v1/actors/$actor/archive" > /dev/null
wait "$stream" || true
head -c 300 "$work/events.txt"; echo
grep -q '^event:' "$work/events.txt" || fail "no event came through"

step "A machine's daemon enrols and connects through Caddy, trusting Caddy's authority"
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) system=linux/amd64 ;;
  Linux-aarch64 | Linux-arm64) system=linux/arm64 ;;
  Darwin-x86_64) system=darwin/amd64 ;;
  Darwin-arm64) system=darwin/arm64 ;;
  *) fail "no machine program for $(uname -s) $(uname -m)" ;;
esac
get -o "$work/acentric-machine" "$url/downloads/machine/$system/acentric-machine"
chmod +x "$work/acentric-machine"
machine_of() {
  get -H 'content-type: application/json' -d "{\"name\":\"$1\",\"agents\":\"*\"}" "$url/v1/machines"
}
# Without it, Caddy's authority is one the daemon does not know: it does not enrol.
made=$(machine_of "untrusted-$run")
if "$work/acentric-machine" enrol --state-dir "$work/untrusted" --server "$url" \
  --id "$(echo "$made" | field "['machine']['id']")" --token "$(echo "$made" | field "['token']")" 2> "$work/untrusted.txt"; then
  fail "a daemon enrolled with a server whose certificate it has no authority for"
fi
echo "without it: $(head -c 160 "$work/untrusted.txt")"
# With it named by SSL_CERT_FILE, as for an organisation's own authority, it enrols and stays.
made=$(machine_of "trusted-$run")
machine=$(echo "$made" | field "['machine']['id']")
rm -rf "$work/machine"
SSL_CERT_FILE="$work/root.crt" "$work/acentric-machine" enrol --state-dir "$work/machine" \
  --server "$url" --id "$machine" --token "$(echo "$made" | field "['token']")"
SSL_CERT_FILE="$work/root.crt" ACENTRIC_MACHINE_SHELL=none \
  "$work/acentric-machine" connect --foreground --state-dir "$work/machine" > "$work/daemon.log" 2>&1 &
daemon=$!
for attempt in $(seq 1 60); do
  [ "$(get "$url/v1/machines/$machine" | field "['online']")" = true ] && break
  [ "$attempt" = 60 ] && { cat "$work/daemon.log" >&2; fail "the machine did not come online"; }
  sleep 1
done
echo "machine $machine is online, through Caddy"

step "The server's own backup, taken when asked, in its volume"
taken=$(get -X POST "$url/v1/backups" | field "['name']")
compose exec -T server ls /backups | grep -qx "$taken" || fail "$taken is not in /backups"
echo "$taken is in /backups"

step "A backup taken beside the running server, checked, and put back with it stopped"
compose exec -T server acentric-server backup - > "$work/backup.tar"
compose exec -T server acentric-server check-backup - < "$work/backup.tar"
# What is done after the backup, which putting it back takes back.
machine_of "after-backup-$run" > /dev/null
compose stop server
compose run --rm --no-deps -T server restore - < "$work/backup.tar"
compose up --detach --wait --wait-timeout 180 || fail "it did not come up on what was put back"
machines=$(get "$url/v1/machines")
echo "$machines" | grep -q "\"trusted-$run\"" || fail "what was backed up is not there"
if echo "$machines" | grep -q "\"after-backup-$run\""; then fail "what came after the backup is still there"; fi
compose exec -T server sh -c 'ls -d /var/lib/acentric/before-restore-*' || fail "what was there before is not kept"
echo "put back: what was backed up is there, what came after is not, and what was is kept aside"

step "Backups copied to a bucket, at a store that speaks S3's API, and one put back from it"
docker run --detach --rm --name "$s3" --network "${project}_default" --tmpfs /data \
  versity/versitygw:v1.10.0 --access test-access-key --secret test-secret-key posix /data > /dev/null
sleep 2
docker exec "$s3" mkdir /data/acentric-test
cat >> "$work/.env" <<ENV
ACENTRIC_BACKUP_URL=s3://acentric-test/acentric
AWS_ENDPOINT_URL_S3=http://$s3:7070
AWS_ACCESS_KEY_ID=test-access-key
AWS_SECRET_ACCESS_KEY=test-secret-key
AWS_REGION=us-east-1
ENV
compose up --detach --wait --wait-timeout 180 || fail "it did not come up with a bucket"
copied=$(get -X POST "$url/v1/backups" | field "['name']")
docker exec "$s3" ls /data/acentric-test/acentric | grep -qx "$copied" || fail "$copied is not in the bucket"
status=$(get "$url/v1/backups")
[ "$(echo "$status" | field "['bucket']['error']")" = null ] || fail "the bucket is not reached: $status"
echo "$status" | python3 -c "import json,sys; s=json.load(sys.stdin); sys.exit(0 if any(b['name']=='$copied' and b['inBucket'] for b in s['items']) else 1)" \
  || fail "$copied is not said to be in the bucket: $status"
echo "$copied is in s3://acentric-test/acentric"
machine_of "after-copy-$run" > /dev/null
compose stop server
compose run --rm --no-deps -T server restore "s3://acentric-test/acentric/$copied"
compose up --detach --wait --wait-timeout 180 || fail "it did not come up on what was put back from the bucket"
machines=$(get "$url/v1/machines")
echo "$machines" | grep -q "\"trusted-$run\"" || fail "what was copied is not there"
if echo "$machines" | grep -q "\"after-copy-$run\""; then fail "what came after the copy is still there"; fi
echo "put back from the bucket"

step "Passed"
