#!/usr/bin/env bash
# Runs the server's image, and deploys an agent to it: the image starts, answers, has the
# workerd it names, and runs agents' code in it.
#
#   scripts/image-smoke.sh [image]      (default acentric-runtime:test)
set -euo pipefail

image=${1:-acentric-runtime:test}
root=$(cd "$(dirname "$0")/.." && pwd)
name=acentric-smoke-$$
port=${SMOKE_PORT:-18080}
jar=$(mktemp)
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -f "$jar"' EXIT

fail() {
  echo "image-smoke: $*" >&2
  docker logs "$name" >&2 2>&1 || true
  exit 1
}

echo "==> workerd in $image"
docker run --rm --entrypoint workerd "$image" --version || fail "the image has no workerd that runs"

for decoder in ffmpeg ffprobe; do
  docker run --rm --entrypoint "$decoder" "$image" -version >/dev/null || fail "missing $decoder"
done

echo "==> starting $image"
docker run -d --name "$name" -p "127.0.0.1:${port}:4000" "$image" >/dev/null
base="http://127.0.0.1:${port}"
for _ in $(seq 1 60); do
  curl -fsS "$base/health" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS "$base/health" | grep -q '"ok":true' || fail "the server is not ready: $(curl -sS "$base/health")"
curl -fsS "$base/health/live" | grep -q '"ok":true' || fail "/health/live did not answer"
curl -sS -D - -o /dev/null "$base/v1/me" | grep -qi '^x-request-id: [0-9a-f]\{16\}' || fail "an answer had no x-request-id"

token=$(docker logs "$name" 2>&1 | sed -n 's/.*setup_token=\([^ ]*\).*/\1/p' | head -1)
[ -n "$token" ] || fail "the server printed no setup token"
curl -fsS -c "$jar" -H 'Content-Type: application/json' \
  -d "{\"token\":\"$token\",\"email\":\"smoke@example.com\",\"password\":\"smoke-password-123\"}" \
  "$base/v1/setup" >/dev/null || fail "setup failed"

echo "==> deploying an agent"
code=$(sed 's/^export //' "$root/sdk/agent/index.js"; cat <<'EOF'

export default new Agent({
  providers: [{ id: 'anthropic' }],
  instructions: 'The image works.',
  tools: {},
});
EOF
)
body=$(python3 -c 'import json,sys; print(json.dumps({"agent":"smoke","code":sys.stdin.read(),"manifest":{"protocol":1}}))' <<<"$code")
answer=$(curl -sS -b "$jar" -H 'Content-Type: application/json' -H "Origin: $base" -d "$body" \
  -w '\n%{http_code}' "$base/v1/deployments")
status=${answer##*$'\n'}
[ "$status" = 201 ] || [ "$status" = 200 ] || fail "deploy answered $status: ${answer%$'\n'*}"

echo "image-smoke: $image starts, and runs agents' code in workerd"
