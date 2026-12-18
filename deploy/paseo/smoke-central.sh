#!/usr/bin/env bash
# Offline mTLS CP admission and DaemonClient handshake smoke for the paseo-central image.
set -euo pipefail

IMAGE=${1:?usage: bash deploy/paseo/smoke-central.sh IMAGE}
SMOKE_LABEL=${APSMOKE_RUN:-paseo-central-local}

tls=$(mktemp -d)
container=
failed=1
cleanup() {
  if [[ -n "$container" ]]; then
    if [[ "$failed" -ne 0 ]]; then
      docker logs "$container" >&2 || true
    fi
    docker rm -fv "$container" >/dev/null 2>&1 || true
  fi
  if ! rm -rf "$tls" 2>/dev/null; then
    docker run --rm --user 0:0 --mount "type=bind,src=$tls,dst=/tls" --entrypoint sh "$IMAGE" \
      -c 'rm -rf /tls/* /tls/.[!.]* /tls/..?*' >/dev/null 2>&1 || true
    rmdir "$tls" 2>/dev/null || true
  fi
}
trap cleanup EXIT

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
  -subj /CN=fixture-ca -keyout "$tls/ca.key" -out "$tls/ca.crt" 2>/dev/null

issue() {
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj "/CN=$1" -addext "subjectAltName=$2" -addext "extendedKeyUsage=$3" \
    -keyout "$tls/$1.key" -out "$tls/$1.csr" 2>/dev/null
  openssl x509 -req -in "$tls/$1.csr" -CA "$tls/ca.crt" -CAkey "$tls/ca.key" \
    -CAcreateserial -copy_extensions copy -days 1 -out "$tls/$1.crt" 2>/dev/null
}

issue cp IP:127.0.0.1 serverAuth
issue tls URI:spiffe://agent-platform/paseo-admission/central clientAuth
issue workerops DNS:workerops.test serverAuth

mkdir "$tls/listener"
mv "$tls/workerops.crt" "$tls/listener/tls.crt"
mv "$tls/workerops.key" "$tls/listener/tls.key"
rm "$tls/ca.key" "$tls/"*.csr
chmod 755 "$tls" "$tls/listener"
chmod 644 "$tls/"*.crt "$tls/listener/tls.crt"
chmod 600 "$tls/"*.key "$tls/listener/tls.key"
if [[ $(id -u) -eq 1000 ]]; then
  : # Already UID 1000 (container paseo user); no ownership change needed.
elif [[ $(id -u) -eq 0 ]]; then
  chown 1000:1000 "$tls/"*.key "$tls/listener/tls.key"
else
  docker run --rm --user 0:0 --mount "type=bind,src=$tls,dst=/tls" --entrypoint chown "$IMAGE" \
    1000:1000 /tls/cp.key /tls/tls.key /tls/listener/tls.key
fi

container=$(docker run -d --network none \
  --label "apsmoke=${SMOKE_LABEL}" \
  --mount "type=bind,src=$tls,dst=/etc/paseo-admission,readonly" \
  -e PASEO_WORKEROPS_TLS_DIR=/etc/paseo-admission/listener \
  -e PASEO_CP_URL=https://127.0.0.1:8091 \
  -e PASEO_RELAY_ENABLED=false \
  "$IMAGE")

deadline=$((SECONDS + 30))
while ! docker exec "$container" curl -fsS --max-time 1 --noproxy '*' \
    --cacert /etc/paseo-admission/ca.crt --resolve workerops.test:6767:127.0.0.1 \
    https://workerops.test:6767/api/health 2>/dev/null \
  | python3 -c 'import json, sys; sys.exit(0 if json.load(sys.stdin).get("status") == "ok" else 1)' 2>/dev/null; do
  if (( SECONDS >= deadline )) || [[ $(docker inspect --format '{{.State.Running}}' "$container") != true ]]; then
    echo "Central did not become ready before CP started" >&2
    exit 1
  fi
  sleep 1
done

docker exec -u 1000:1000 -i "$container" node --input-type=module <<'NODE'
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import { readFileSync } from "node:fs";
import { createServer } from "node:https";
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";

const require = createRequire(readFileSync("/etc/paseo-server-entry", "utf8").trim());
const { WebSocket } = require("ws");
const { DaemonClient } = await import(pathToFileURL(require.resolve("@getpaseo/client/internal/daemon-client")));
const host = "central-smoke.invalid";
const password = randomUUID();
const serverId = "srv_centralsmoke";
const tls = (file) => readFileSync(`/etc/paseo-admission/${file}`);

const cp = createServer({
  key: tls("cp.key"), cert: tls("cp.crt"), ca: tls("ca.crt"),
  minVersion: "TLSv1.3", requestCert: true, rejectUnauthorized: true,
}, async (request, response) => {
  try {
    const chunks = [];
    for await (const chunk of request) chunks.push(chunk);
    const input = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    if (request.method !== "POST" || request.url !== "/internal/paseo/v1/remote-admit" ||
        request.socket.getPeerCertificate().subjectaltname !== "URI:spiffe://agent-platform/paseo-admission/central" ||
        input.mode !== "online-v2" || input.host !== host || input.password !== password) throw new Error();
    response.writeHead(200, { "content-type": "application/json" });
    response.end(JSON.stringify({
      version: { epoch: 1, sequence: 1 }, revision: 1,
      workerId: "ctr-000000000001", serverId,
      target: { url: "wss://worker.invalid:4601/v1/process", tlsServerName: "worker.invalid", podUid: "fake-pod" },
      workerProviders: ["codex"],
      permissions: ["daemon.read"],
    }));
  } catch {
    response.writeHead(401, { "content-type": "application/json" }).end('{"code":"invalid_credentials"}');
  }
});

const timer = setTimeout(() => process.exit(1), 15_000);
const client = new DaemonClient({
  url: "wss://127.0.0.1:6767/ws", appVersion: "0.18.2", password, clientId: "central-smoke",
  reconnect: { enabled: false },
  webSocketFactory: (url, options) =>
    new WebSocket(url, options?.protocols, {
      ca: tls("ca.crt"), servername: "workerops.test", headers: { ...options?.headers, Host: host },
    }),
});

try {
  const listening = once(cp, "listening");
  cp.listen(8091, "127.0.0.1");
  await listening;
  await client.connect();
  if (client.getLastServerInfoMessage()?.serverId !== serverId) throw new Error();
} catch {
  console.error("Central CP handshake smoke failed");
  process.exitCode = 1;
} finally {
  await client.close();
  cp.close();
  cp.closeAllConnections();
  clearTimeout(timer);
}
NODE

failed=0
echo ">> paseo-central mTLS CP admission smoke passed"
