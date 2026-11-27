#!/bin/sh
set -eu

for agent in codex omp; do
    if command -v "$agent" >/dev/null || [ -e "/opt/agents/$agent" ]; then
        echo "Unexpected $agent program in the resident base" >&2
        exit 1
    fi
done
version=$(paseo-worker --link-version)
test "$version" = central-v1

fixture=$(mktemp -d)
export PASEO_HOME="$fixture/home" PASEO_LINK_TLS_DIR="$fixture/tls"
export PASEO_WORKER_ID=ctr-000000000001 POD_UID=release-smoke-pod
export PASEO_EXPECTED_SERVER_ID=srv_releaseSmoke PASEO_INIT_SERVER_ID=1
export PASEO_LINK_VERSION="$version" PASEO_PASSWORD=local-fixture-password
mkdir -p "$PASEO_HOME" "$PASEO_LINK_TLS_DIR"
node --input-type=module -e '
  import { loadOrCreateDaemonKeyPair } from "/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js";
  await loadOrCreateDaemonKeyPair(process.env.PASEO_HOME);
'
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=localhost \
  -addext 'subjectAltName=DNS:localhost' -keyout "$PASEO_LINK_TLS_DIR/tls.key" -out "$PASEO_LINK_TLS_DIR/tls.crt" 2>"$fixture/tls.log"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=smoke-central \
  -addext 'basicConstraints=critical,CA:TRUE' -keyout "$fixture/client.key" -out "$PASEO_LINK_TLS_DIR/central-client-ca.crt" 2>>"$fixture/tls.log"
openssl genpkey -algorithm ED25519 -out "$fixture/grant.key"
openssl pkey -in "$fixture/grant.key" -pubout -out "$PASEO_LINK_TLS_DIR/grant-public.pem"

resident-paseo >"$fixture/paseo.log" 2>&1 &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null || :; wait "$pid" 2>/dev/null || :' EXIT
for attempt in $(seq 1 25); do
    if node /opt/agent-runtime/dist/paseo/link-health.js; then
        if curl --silent --max-time 2 --cacert "$PASEO_LINK_TLS_DIR/tls.crt" https://localhost:7771/ >/dev/null; then
            echo 'Worker endpoint accepted a client without its certificate' >&2
            exit 1
        fi
        code=$(curl --silent --max-time 2 --cacert "$PASEO_LINK_TLS_DIR/tls.crt" \
            --cert "$PASEO_LINK_TLS_DIR/central-client-ca.crt" --key "$fixture/client.key" \
            --output /dev/null --write-out '%{http_code}' https://localhost:7771/)
        test "$code" = 404
        printf '%s\n' "$version"
        exit 0
    fi
    kill -0 "$pid" 2>/dev/null || break
    sleep 1
done
cat "$fixture/paseo.log" >&2
curl --silent --max-time 2 --include -H "Authorization: Bearer $PASEO_PASSWORD" http://127.0.0.1:6767/_paseo/local/link-status >&2 || :
exit 1
