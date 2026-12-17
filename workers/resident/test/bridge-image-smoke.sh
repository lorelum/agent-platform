#!/usr/bin/env bash
# Entrypoint smoke for the final resident image and its fixed program assets.
set -euo pipefail
image=${1:?usage: bash workers/resident/test/bridge-image-smoke.sh IMAGE CODEX_ASSETS_IMAGE OMP_ASSETS_IMAGE [PROGRAM_VOLUME]}
codex_assets=${2:?pass the pinned Codex asset image}
omp_assets=${3:?pass the pinned OMP asset image}
# A borrowed volume is private to the calling smoke. All ordinary readers must
# finish before the bridge installs its custom runner and instrumented Codex launcher.
shared_volume=${4:-}
asset_start=$SECONDS
fixture=$(mktemp -d "$PWD/.ap454-smoke.XXXXXX")
container=
volume=
cleanup() {
  if [ -n "$container" ]; then
    docker logs "$container" >&2 || true
    docker rm -f "$container" >/dev/null
  fi
  if [ -n "$volume" ]; then
    docker volume rm "$volume" >/dev/null
  fi
  rm -rf "$fixture"
}
trap cleanup EXIT
umask 077
uid=fixture-pod
prefix=spiffe://agent-platform/worker-bridge
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 1 \
  -subj /CN=fixture-ca -keyout "$fixture/ca.key" -out "$fixture/ca.pem" 2>/dev/null
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 1 \
  -subj /CN=fixture-worker-ca -keyout "$fixture/worker-ca.key" -out "$fixture/worker-ca.pem" 2>/dev/null
issue() {
  local role=$1 eku=$2 san=$3 issuer=$4
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -subj "/CN=$role" \
    -keyout "$fixture/$role.key" -out "$fixture/$role.csr" 2>/dev/null
  printf 'basicConstraints=critical,CA:FALSE\nextendedKeyUsage=%s\nsubjectAltName=%s\n' "$eku" "$san" > "$fixture/$role.ext"
  openssl x509 -req -in "$fixture/$role.csr" -CA "$fixture/$issuer.pem" -CAkey "$fixture/$issuer.key" \
    -CAcreateserial -days 1 -extfile "$fixture/$role.ext" -out "$fixture/$role.pem" 2>/dev/null
}
issue worker serverAuth "URI:$prefix/worker/$uid,IP:127.0.0.1" worker-ca
issue central clientAuth "URI:$prefix/central" ca
issue run clientAuth "URI:$prefix/run-control-plane" worker-ca
issue wrong-run clientAuth "URI:$prefix/run-control-plane" ca
issue wrong-central clientAuth "URI:$prefix/central" worker-ca
cat "$fixture/worker-ca.pem" >> "$fixture/worker.pem"
rm "$fixture/ca.key" "$fixture/worker-ca.key"
openssl rand -hex 24 | tr -d '\n' > "$fixture/ipc-token"
mkdir "$fixture/omp-config"
printf '%s\n' 'ap-plain-text-canary' > "$fixture/omp-config/note.txt"
printf '%s\n' '{"setupVersion":2,"enabledModels":["offline/smoke"],"modelRoles":{"default":"offline/smoke"}}' > "$fixture/omp-config/config.yml"
printf '%s\n' '{"providers":{"offline":{"api":"openai-completions","baseUrl":"http://127.0.0.1:18765/v1","apiKey":"smoke-only","models":[{"id":"smoke","name":"Offline smoke","contextWindow":400000,"maxTokens":16384},{"id":"reasoner","name":"Offline reasoner","reasoning":true,"thinking":{"mode":"effort","efforts":["minimal","high"],"defaultLevel":"minimal"},"compat":{"thinkingFormat":"openrouter","supportsReasoningEffort":true},"contextWindow":400000,"maxTokens":16384},{"id":"always-on","name":"Offline lowest-effort route","reasoning":true,"thinking":{"mode":"effort","efforts":["low"]},"compat":{"supportsReasoningEffort":true},"contextWindow":400000,"maxTokens":16384}]}}}' > "$fixture/omp-config/models.yml"
# Model fixtures contain no credentials; the nested runner must read them
# even when the fixture host's file owner differs from the sandbox user.
chmod a+rx "$fixture/omp-config"
chmod a+r "$fixture/omp-config/"*
mkdir "$fixture/platform-mcp" "$fixture/codex-config"
snapshot="$fixture/platform-mcp/snapshot.json"
cat > "$snapshot" <<'JSON'
{"agents":{"omp":[{"id":"mcp-111111111111111111111111","enabled":true,"transport":"http","url":"http://127.0.0.1:18766/mcp","headers":{"X-Smoke-Fixture":"platform-accepted"}},{"id":"mcp-222222222222222222222222","enabled":true,"transport":"stdio","command":"/bin/false"}]},"owned":{"omp":["mcp-111111111111111111111111","mcp-222222222222222222222222"]}}
JSON
digest=$(sha256sum "$snapshot" | cut -d' ' -f1)
mv "$snapshot" "$fixture/platform-mcp/$digest.json"
printf '%s\n' "$digest" > "$fixture/codex-config/mcp-digest"
mkdir -p "$fixture/custom-mcp" "$fixture/web-search"
printf '%s\n' '{"sources":{"mcp-111111111111111111111111":{"url":"http://127.0.0.1:18766/custom","headers":{"X-Smoke-Fixture":"custom-only"}}}}' > "$fixture/custom-mcp/source.json"
printf '%s\n' '{"providers":[{"provider":"tavily","apiKey":"smoke-tavily-secret","endpoint":"http://127.0.0.1:18766/tavily"},{"provider":"exa","apiKey":"smoke-exa-secret","endpoint":"http://127.0.0.1:18766/exa"}]}' > "$fixture/web-search/config.json"
cp workers/resident/test/bridge-image-probe.mjs "$fixture/probe.mjs"
cp workers/resident/test/agent-run-image-probe.mjs "$fixture/run-probe.mjs"
cat > "$fixture/codex" <<'SH'
#!/bin/sh
set -eu
touch /workspace/native-spawned
test "$#" -eq 1 && test "$1" = app-server
test -z "${IPC_TOKEN_FILE:-}${WORKER_BRIDGE_TLS_KEY:-}"
test ! -e /etc/worker-bridge/custom-mcp/source.json
test ! -e /etc/worker-bridge/web-search/config.json
test "$(pwd)" = /workspace
namespace=$(readlink /proc/self/ns/pid)
test "$namespace" = "$(readlink /proc/1/ns/pid)"
printf '%s\n' "$namespace" > /workspace/native-spawned
exec /opt/agents/codex/node_modules/.bin/codex-native "$@"
SH
chmod +x "$fixture/codex"
docker run --rm --pull=never --network none --read-only --entrypoint sh "$omp_assets" -ec '
  export PATH=/opt/agent-assets/omp/bin:$PATH
  omp --version
  test ! -e /opt/agent-assets/omp/runner
  test ! -L /opt/agent-assets/omp/runner
'
echo "Ordinary OMP image subpath launched the CLI without custom runner assets"
if [ -z "$shared_volume" ]; then
  volume=$(docker volume create)
  programs="type=volume,src=$volume,dst=/opt/agents"
  docker run --rm --pull=never --network none --read-only \
    --mount "$programs" "$codex_assets" /opt/agents/codex
  docker run --rm --pull=never --network none --read-only \
    --mount "$programs" "$omp_assets" /opt/agents/omp
else
  programs="type=volume,src=$shared_volume,dst=/opt/agents"
fi
# Prepare the #520 split read-only layout (/opt/agents/omp without runner/ +
# /opt/agents/omp-custom/runner) so bridge smoke proves real bwrap projection
# with actual Bun, SDK, node_modules, native-tools.ts, and LSP assets.
docker run --rm --pull=never --network none --read-only --entrypoint sh \
  --mount "$programs" "$omp_assets" -ec '
    mkdir -p /opt/agents/omp-custom
    cp -a /opt/agent-assets/omp-custom/runner /opt/agents/omp-custom/runner
  '
docker run --rm --pull=never --network none --entrypoint sh \
  --mount "$programs,readonly" \
  --mount "type=bind,src=$PWD/agents/omp/resident/runner/capability-test.ts,dst=/tmp/capability-test.ts,readonly" \
  "$omp_assets" -ec '
    test ! -e /opt/agents/omp/runner
    test ! -L /opt/agents/omp/runner
    test -f /opt/agents/omp-custom/runner/run.ts
    cp -a /opt/agents/omp-custom/runner /opt/agent-assets/omp/runner
    ln -s /opt/agent-assets/omp/node_modules /tmp/node_modules
    ln -s /opt/agent-assets/omp/runner/run.ts /tmp/run.ts
    exec /opt/agents/omp/bin/bun run /tmp/capability-test.ts
  '
docker run --rm --pull=never --network none --read-only --entrypoint sh \
  --mount "$programs" --mount "type=bind,src=$fixture,dst=/fixture,readonly" "$image" -ec '
    cd /opt/agents/codex/node_modules/.bin
    mv codex codex-native
    cp /fixture/codex codex
  '
echo "Bridge asset preparation (including fixture and capability check): $((SECONDS - asset_start))s"

start_worker() {
  docker run --pull=never --network none -d "$@" \
    --tmpfs /workspace --tmpfs /root/.codex --tmpfs /var/lib/worker-content \
    --tmpfs /var/lib/omp-state \
    --tmpfs /run/platform-mcp \
    --mount "type=bind,src=$fixture/omp-config,dst=/etc/omp-config,readonly" \
    --mount "type=bind,src=$fixture/codex-config,dst=/etc/codex-config,readonly" \
    --mount "type=bind,src=$fixture/platform-mcp,dst=/etc/platform-mcp,readonly" \
    --mount "type=bind,src=$fixture/custom-mcp,dst=/etc/worker-bridge/custom-mcp,readonly" \
    --mount "type=bind,src=$fixture/web-search,dst=/etc/worker-bridge/web-search,readonly" \
    --mount "type=bind,src=$fixture,dst=/fixture,readonly" \
    --mount "$programs,readonly" \
    -e IPC_TOKEN_FILE=/fixture/ipc-token \
    -e "WORKER_BRIDGE_POD_UID=$uid" -e WORKER_BRIDGE_TLS_CERT=/fixture/worker.pem \
    -e WORKER_TERMINAL_LISTEN=127.0.0.1:4602 -e PASEO_WORKER_HOST=ctr-000000000001.fixture.test \
    -e WORKER_BRIDGE_TLS_KEY=/fixture/worker.key -e WORKER_BRIDGE_CLIENT_CA=/fixture/ca.pem "$image"
}
process_start=$SECONDS
container=$(start_worker)
timeout 30s docker exec -e BRIDGE_TEST_DENIED=1 "$container" node /fixture/probe.mjs
docker rm -f "$container" >/dev/null
container=
echo "Bridge restricted-process smoke: $((SECONDS - process_start))s"
process_start=$SECONDS
# Match the Worker Pod's unmasked /proc for isolated Run and native tool processes.
container=$(start_worker --security-opt seccomp=unconfined --security-opt apparmor=unconfined \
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
  test ! -e /opt/agents/omp/runner
  test ! -L /opt/agents/omp/runner
  test -f /opt/agents/omp-custom/runner/run.ts
  for tool in gh git git-credential-platform-github lark-cli mcp-config; do command -v "$tool"; done
  ! pgrep -f "[c]odex app-server|[o]mp --mode rpc-ui|[p]aseo.*supervisor-entrypoint"
'
docker exec -w /workspace "$container" sh -eu -c '
  printf existing > "$HOME/.ap-native-terminal-smoke"
  export EXPECTED_PID_NS="$(readlink /proc/self/ns/pid)" EXPECTED_NET_NS="$(readlink /proc/self/ns/net)"
  /usr/local/bin/worker-terminal-shell /workspace --native-argv-v1 -- /bin/sh -eu -c '"'"'
    test "$(id -u)" = 0
    test "$(cat "$HOME/.ap-native-terminal-smoke")" = existing
    test "$(readlink /proc/self/ns/pid)" = "$EXPECTED_PID_NS"
    test "$(readlink /proc/self/ns/net)" = "$EXPECTED_NET_NS"
    printf updated > "$HOME/.ap-native-terminal-smoke"
  '"'"'
  test "$(cat "$HOME/.ap-native-terminal-smoke")" = updated
  rm "$HOME/.ap-native-terminal-smoke"
'
timeout 60s docker exec "$container" node /fixture/probe.mjs
echo "Bridge live entrypoint, native terminal and RPC smoke: $((SECONDS - process_start))s"
process_start=$SECONDS
# Covers multiple independent SDK processes for both interactive turns and result file delivery.
timeout 300s docker exec "$container" node /fixture/run-probe.mjs
echo "Bridge live Agent Run probe: $((SECONDS - process_start))s"
process_start=$SECONDS
docker exec "$container" sh -c 'kill -KILL "$(supervisorctl -c /etc/supervisor/supervisord.conf pid worker-bridge)"'
exit_code=$(timeout 20s docker wait "$container")
test "$(docker inspect --format '{{.State.Running}} {{.State.Pid}}' "$container")" = 'false 0'
printf 'bridge SIGKILL stopped the resident container (exit %s)\n' "$exit_code"
echo "Bridge failure exit: $((SECONDS - process_start))s"
