#!/bin/sh
# Puts this recipe's server on the cluster kubectl is set to, as it is, and checks what it is
# used for, through a port-forward to its Service:
#
#   ACENTRIC_VERSION=test deploy/kubernetes/test.sh
#
# The image ghcr.io/acentricai/acentric-runtime:$ACENTRIC_VERSION must be one the cluster has or
# can pull (kind load docker-image …). It needs kubectl, curl, openssl and python3. It makes the
# namespace acentric, and removes it at the end, with its volumes. The machine program it runs
# goes in a folder of its own.

set -eu
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
version=${ACENTRIC_VERSION:?the image version to test, such as 0.0.1}
port=${PORT:-4710}
url="http://127.0.0.1:$port"
work=${WORK:-${TMPDIR:-/tmp}/acentric-kubernetes-test}
rm -rf "$work" && mkdir -p "$work/overlay" && cp -R "$here/base" "$work/base"
key=$(openssl rand -hex 24)
step() { printf '\n== %s\n' "$*"; }
fail() {
  printf 'FAILED: %s\n' "$*" >&2
  kubectl -n acentric get pods -o wide >&2 || true
  kubectl -n acentric logs statefulset/acentric-server --tail 40 >&2 || true
  exit 1
}
field() { python3 -c "import json,sys; v=json.load(sys.stdin)$1; print(json.dumps(v) if isinstance(v,(dict,list,bool)) or v is None else v)"; }
forward=''
daemon=''
cleanup() {
  [ -n "$daemon" ] && kill "$daemon" 2>/dev/null || true
  [ -n "$forward" ] && kill "$forward" 2>/dev/null || true
  kubectl delete namespace acentric --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

# The recipe as it is, with only the version, and where the test reaches it, of its own.
cat > "$work/overlay/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../base
images:
  - name: ghcr.io/acentricai/acentric-runtime
    newTag: $version
configMapGenerator:
  - name: acentric-settings
    behavior: merge
    literals:
      - ACENTRIC_PUBLIC_URL=$url
      # Anthropic's API is a stand-in in the server's pod, which takes any key: an actor is
      # made with a model account, whose key is checked when it is added, and no model is called.
      - ACENTRIC_ANTHROPIC_API_URL=http://127.0.0.1:9998
EOF

step "The namespace, the keys, and the server"
kubectl create namespace acentric --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n acentric create secret generic acentric-keys \
  --from-literal=secret-key="$(openssl rand -hex 32)" \
  --from-literal=admin-key="$key"
kubectl apply -k "$work/overlay"
kubectl -n acentric rollout status statefulset/acentric-server --timeout 240s || fail "the server did not start"
if kubectl -n acentric exec acentric-server-0 -- env | grep -q '^ACENTRIC_SECRET_KEY=\|^ACENTRIC_ADMIN_KEY='; then
  fail "a key is in the server's environment"
fi
echo "its keys are files of the Secret, not its environment"

forwarded() {
  kubectl -n acentric port-forward service/acentric-server "$port:80" > "$work/forward.log" 2>&1 &
  forward=$!
  for attempt in $(seq 1 30); do
    curl --fail --silent --output /dev/null "$url/health" && return 0
    sleep 1
  done
  fail "no answer through the port-forward"
}
forwarded
get() { curl --fail --silent --show-error -H "authorization: Bearer $key" "$@"; }

step "Its version"
health=$(get "$url/health")
echo "$health"
echo "$health" | grep -q '"ok":true' || fail "the server is not up"

step "Its backups go on their own volume, and its metrics are on a port of their own"
backups=$(get "$url/v1/backups")
[ "$(echo "$backups" | field "['dir']")" = /backups ] || fail "its backups are not on /backups: $backups"
metrics=$(kubectl -n acentric exec acentric-server-0 -- curl -fsS http://127.0.0.1:9090/metrics)
echo "$metrics" | grep -q '^acentric_' || fail "no metrics at :9090/metrics"
if kubectl -n acentric get service acentric-server -o jsonpath='{.spec.ports[*].port}' | grep -qw 9090; then
  fail "the metrics are on the Service"
fi
echo "backups on /backups, and metrics at :9090/metrics, not through the Service"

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
kubectl -n acentric exec acentric-server-0 -- sh -c 'nohup node -e "$0" > /dev/null 2>&1 &' \
  "$(cat "$here/../anthropic-stand-in.js")"
for attempt in $(seq 1 10); do
  get -H 'content-type: application/json' \
    -d '{"provider":"anthropic","name":"test","apiKey":"a-key-for-the-stand-in","default":true}' \
    "$url/v1/accounts" > /dev/null 2>&1 && break
  [ "$attempt" = 10 ] && fail "no model account was added"
  sleep 1
done
echo "test is Anthropic's default"

step "An actor, and its events"
actor=$(get -H 'content-type: application/json' \
  -d '{"model":{"provider":"anthropic","id":"claude-opus-5-5","reasoning":"medium"}}' \
  "$url/v1/agents/$agent/actors" | field "['actor']['id']")
echo "actor $actor"
curl --silent --no-buffer --max-time 6 -H "authorization: Bearer $key" \
  "$url/v1/actors/$actor/events" > "$work/events.txt" &
stream=$!
sleep 2
get -X POST "$url/v1/actors/$actor/archive" > /dev/null
wait "$stream" || true
grep -q '^event:' "$work/events.txt" || fail "no event came"
head -c 200 "$work/events.txt"; echo

step "A machine enrols, and its daemon stays connected"
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) system=linux/amd64 ;;
  Linux-aarch64 | Linux-arm64) system=linux/arm64 ;;
  Darwin-x86_64) system=darwin/amd64 ;;
  Darwin-arm64) system=darwin/arm64 ;;
  *) fail "no machine program for $(uname -s) $(uname -m)" ;;
esac
get -o "$work/acentric-machine" "$url/downloads/machine/$system/acentric-machine"
chmod +x "$work/acentric-machine"
made=$(get -H 'content-type: application/json' -d '{"name":"test-box","agents":"*"}' "$url/v1/machines")
machine=$(echo "$made" | field "['machine']['id']")
"$work/acentric-machine" enrol --state-dir "$work/machine" --server "$url" --id "$machine" --token "$(echo "$made" | field "['token']")"
ACENTRIC_MACHINE_SHELL=none "$work/acentric-machine" connect --foreground --state-dir "$work/machine" > "$work/daemon.log" 2>&1 &
daemon=$!
online() {
  for attempt in $(seq 1 60); do
    [ "$(get "$url/v1/machines/$machine" 2>/dev/null | field "['online']" 2>/dev/null)" = true ] && return 0
    sleep 1
  done
  return 1
}
online || { cat "$work/daemon.log" >&2; fail "the machine did not come online"; }
echo "machine $machine is online"

step "Its pod is replaced: what it kept is there, and the daemon connects again"
kill "$forward" 2>/dev/null || true
kubectl -n acentric delete pod acentric-server-0 --wait=true
kubectl -n acentric rollout status statefulset/acentric-server --timeout 240s || fail "it did not start again"
forwarded
[ "$(get "$url/v1/agents?name=hello" | field "['items'][0]['id']")" = "$agent" ] || fail "the agent is gone"
[ "$(get "$url/v1/actors/$actor" | field "['id']")" = "$actor" ] || fail "the actor is gone"
online || { cat "$work/daemon.log" >&2; fail "the machine did not come back online"; }
echo "the agent, the actor and the machine are as they were"

step "A backup taken beside the running server, and put back by a pod of its own with it stopped"
kubectl -n acentric exec acentric-server-0 -- acentric-server backup - > "$work/backup.tar"
get -H 'content-type: application/json' -d '{"name":"after-backup"}' "$url/v1/machines" > /dev/null
kill "$forward" 2>/dev/null || true
kubectl -n acentric scale statefulset/acentric-server --replicas=0
kubectl -n acentric wait --for=delete pod/acentric-server-0 --timeout=120s
image=$(kubectl -n acentric get statefulset/acentric-server -o jsonpath='{.spec.template.spec.containers[0].image}')
kubectl -n acentric run acentric-restore --image="$image" --restart=Never --rm -i --quiet \
  --overrides="$(cat <<JSON
{
  "spec": {
    "enableServiceLinks": false,
    "securityContext": { "runAsNonRoot": true, "runAsUser": 10001, "runAsGroup": 10001, "fsGroup": 10001 },
    "volumes": [
      { "name": "data", "persistentVolumeClaim": { "claimName": "data-acentric-server-0" } },
      { "name": "keys", "secret": { "secretName": "acentric-keys", "defaultMode": 288 } }
    ],
    "containers": [{
      "name": "acentric-restore",
      "image": "$image",
      "stdin": true,
      "stdinOnce": true,
      "args": ["restore", "-"],
      "env": [{ "name": "ACENTRIC_SECRET_KEY_FILE", "value": "/run/secrets/acentric/secret-key" }],
      "volumeMounts": [
        { "name": "data", "mountPath": "/var/lib/acentric" },
        { "name": "keys", "mountPath": "/run/secrets/acentric", "readOnly": true }
      ]
    }]
  }
}
JSON
)" < "$work/backup.tar"
kubectl -n acentric scale statefulset/acentric-server --replicas=1
kubectl -n acentric rollout status statefulset/acentric-server --timeout 240s || fail "it did not start on what was put back"
forwarded
machines=$(get "$url/v1/machines")
echo "$machines" | grep -q '"test-box"' || fail "what was backed up is not there"
if echo "$machines" | grep -q '"after-backup"'; then fail "what came after the backup is still there"; fi
echo "put back: what was backed up is there, and what came after is not"

step "Passed"
