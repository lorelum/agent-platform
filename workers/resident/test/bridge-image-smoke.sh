#!/usr/bin/env bash
# Entrypoint smoke for an already-built bridge-candidate image.
set -euo pipefail
image=${1:?usage: bash workers/resident/test/bridge-image-smoke.sh IMAGE}
fixture=$(mktemp -d "$PWD/.ap454-smoke.XXXXXX")
container=
cleanup() {
  if [ -n "$container" ]; then
    docker logs "$container" >&2 || true
    docker rm -f "$container" >/dev/null
  fi
  rm -rf "$fixture"
}
trap cleanup EXIT
umask 077
uid=fixture-pod
prefix=spiffe://agent-platform/worker-bridge
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 1 \
  -subj /CN=fixture-ca -keyout "$fixture/ca.key" -out "$fixture/ca.pem" 2>/dev/null
issue() {
  local role=$1 eku=$2 san=$3
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -subj "/CN=$role" \
    -keyout "$fixture/$role.key" -out "$fixture/$role.csr" 2>/dev/null
  printf 'basicConstraints=critical,CA:FALSE\nextendedKeyUsage=%s\nsubjectAltName=%s\n' "$eku" "$san" > "$fixture/$role.ext"
  openssl x509 -req -in "$fixture/$role.csr" -CA "$fixture/ca.pem" -CAkey "$fixture/ca.key" \
    -CAcreateserial -days 1 -extfile "$fixture/$role.ext" -out "$fixture/$role.pem" 2>/dev/null
}
issue worker serverAuth "URI:$prefix/worker/$uid,IP:127.0.0.1"
issue central clientAuth "URI:$prefix/central"
rm "$fixture/ca.key"
openssl rand -hex 24 | tr -d '\n' > "$fixture/ipc-token"
cp workers/resident/test/bridge-image-probe.mjs "$fixture/probe.mjs"
cat > "$fixture/codex" <<'SH'
#!/bin/sh
set -eu
test "$#" -eq 1 && test "$1" = app-server
test -z "${IPC_TOKEN_FILE:-}${WORKER_BRIDGE_TLS_KEY:-}"
test "$(pwd)" = /workspace
bwrap --unshare-user --unshare-pid --dev-bind / / --proc /proc -- test -d /workspace
setsid sleep 60 &
touch /workspace/native-spawned
printf 'ready %s %s\n' "$(readlink /proc/self/ns/pid)" "$(cat /proc/1/comm)"
wait
SH
chmod +x "$fixture/codex"
start_candidate() {
  docker run --pull=never --network none -d "$@" \
    --tmpfs /workspace --tmpfs /root/.codex --tmpfs /var/lib/worker-content \
    --mount "type=bind,src=$fixture,dst=/fixture,readonly" \
    --mount "type=bind,src=$fixture/codex,dst=/opt/agents/codex/node_modules/.bin/codex,readonly" \
    -e IPC_TOKEN_FILE=/fixture/ipc-token \
    -e "WORKER_BRIDGE_POD_UID=$uid" -e WORKER_BRIDGE_TLS_CERT=/fixture/worker.pem \
    -e WORKER_BRIDGE_TLS_KEY=/fixture/worker.key -e WORKER_BRIDGE_CLIENT_CA=/fixture/ca.pem "$image"
}
container=$(start_candidate)
timeout 15s docker exec -e BRIDGE_TEST_DENIED=1 "$container" node /fixture/probe.mjs
docker rm -f "$container" >/dev/null
# Match the Worker Pod's unmasked /proc for the nested sandbox.
container=$(start_candidate --security-opt seccomp=unconfined --security-opt apparmor=unconfined \
  --security-opt systempaths=unconfined)
for _ in {1..50}; do
  if docker exec "$container" sh -c 'test -S /tmp/supervisor.sock && supervisorctl -c /etc/supervisor/supervisord.conf status' > "$fixture/status" 2>/dev/null &&
     grep -q '^agent-runtime .*RUNNING' "$fixture/status" && grep -q '^worker-bridge .*RUNNING' "$fixture/status"; then
    break
  fi
  sleep 0.2
done
cat "$fixture/status"
test "$(wc -l < "$fixture/status")" -eq 2
docker exec "$container" sh -eu -c '
  test "$(readlink /root/.agents/skills)" = /var/lib/worker-content/skills
  for tool in gh git git-credential-platform-github lark-cli mcp-config; do command -v "$tool"; done
  ! pgrep -f "[c]odex app-server|[o]mp --mode rpc-ui|[p]aseo.*supervisor-entrypoint"
'
docker exec -d "$container" sh -c 'node /fixture/probe.mjs > /workspace/probe.log 2>&1 || touch /workspace/probe-failed'
for _ in {1..50}; do
  if docker exec "$container" sh -c 'test -e /workspace/probe-ready || test -e /workspace/probe-failed' 2>/dev/null; then break; fi
  sleep 0.2
done
docker exec "$container" cat /workspace/probe.log
docker exec "$container" test -e /workspace/probe-ready
docker exec "$container" sh -c 'kill -KILL "$(supervisorctl -c /etc/supervisor/supervisord.conf pid worker-bridge)"'
exit_code=$(timeout 20s docker wait "$container")
test "$(docker inspect --format '{{.State.Running}} {{.State.Pid}}' "$container")" = 'false 0'
printf 'bridge SIGKILL stopped the candidate container (exit %s)\n' "$exit_code"
