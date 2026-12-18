#!/usr/bin/env bash
# ==============================================================================
# Non-destructive mTLS certificate bootstrap for self-hosted AgentPlatform.
#
# Generates three independent ECDSA P-256 root CAs and all required leaf certs
# matching the exact SPIFFE URI SANs, DNS SANs, and EKUs enforced by
# control-plane, worker-bridge, and paseo-central:
#   1. Admission CA       -> paseo-cp-admission, paseo-central-admission,
#                            paseo-central-listener
#   2. Worker Signing CA  -> paseo-worker-ca (+ public cert in paseo-central-bridge)
#   3. Bridge Client CA   -> paseo-worker-probe, paseo-central-bridge
#
# Writes Kubernetes Secret manifests to <output-dir>/secrets.yaml and raw PEM
# files under <output-dir>/pki/. Refuses to overwrite an existing <output-dir>.
# ==============================================================================
set -euo pipefail
umask 077

NAMESPACE="agent-platform"
DOMAIN="agent-platform.example.com"
CA_DAYS="3650"
LEAF_DAYS="365"

usage() {
  cat <<'EOF'
Usage: bootstrap-certs.sh [OPTIONS] <output-dir>

Options:
  --namespace <ns>      Target Kubernetes namespace (default: agent-platform)
  --domain <suffix>     Multi-label Paseo domain suffix matching
                        CONTROL_PLANE_PASEO_DOMAIN_SUFFIX
                        (default: agent-platform.example.com)
  --ca-days <days>      Root CA validity in days (default: 3650)
  --leaf-days <days>    Leaf certificate validity in days (default: 365)
  -h, --help            Show this help message

Example:
  bash deploy/self-hosted/bootstrap-certs.sh \
    --namespace agent-platform \
    --domain agent.example.com \
    /tmp/agent-platform-certs
EOF
}

OUT_DIR=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --namespace)
      [[ $# -ge 2 ]] || { echo "Error: --namespace requires a value" >&2; exit 1; }
      NAMESPACE="$2"
      shift 2
      ;;
    --domain)
      [[ $# -ge 2 ]] || { echo "Error: --domain requires a value" >&2; exit 1; }
      DOMAIN="$2"
      shift 2
      ;;
    --ca-days)
      [[ $# -ge 2 ]] || { echo "Error: --ca-days requires a value" >&2; exit 1; }
      CA_DAYS="$2"
      shift 2
      ;;
    --leaf-days)
      [[ $# -ge 2 ]] || { echo "Error: --leaf-days requires a value" >&2; exit 1; }
      LEAF_DAYS="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      echo "Error: unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
    *)
      if [[ -n "$OUT_DIR" ]]; then
        echo "Error: unexpected extra argument: $1" >&2
        usage >&2
        exit 1
      fi
      OUT_DIR="$1"
      shift
      ;;
  esac
done

if [[ -z "$OUT_DIR" ]]; then
  echo "Error: <output-dir> is required" >&2
  usage >&2
  exit 1
fi

# Fail closed if the output path already exists (non-destructive guarantee).
if [[ -e "$OUT_DIR" ]]; then
  echo "Error: output path already exists (refusing to overwrite): $OUT_DIR" >&2
  exit 1
fi

if [[ ! "$NAMESPACE" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || (( ${#NAMESPACE} > 63 )); then
  echo "Error: invalid Kubernetes namespace (must be a DNS-1123 label): $NAMESPACE" >&2
  exit 1
fi

if [[ ! "$DOMAIN" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$ ]]; then
  echo "Error: invalid domain suffix (must match lowercase multi-label DNS, e.g. agent.example.com): $DOMAIN" >&2
  exit 1
fi

if [[ ! "$CA_DAYS" =~ ^[1-9][0-9]*$ ]] || [[ ! "$LEAF_DAYS" =~ ^[1-9][0-9]*$ ]]; then
  echo "Error: --ca-days and --leaf-days must be positive integers" >&2
  exit 1
fi

if (( CA_DAYS < 2 )); then
  echo "Error: --ca-days must be at least 2 (CP requires Worker CA NotAfter > now + 24h)" >&2
  exit 1
fi

for tool in openssl base64; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "Error: required command not found on PATH: $tool" >&2
    exit 1
  fi
done

STAGE_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$STAGE_DIR"
}
trap cleanup EXIT

PKI_DIR="${STAGE_DIR}/pki"
WORK_DIR="${STAGE_DIR}/work"
mkdir -p "$PKI_DIR" "$WORK_DIR"

gen_ca() {
  local name="$1"
  local cn="$2"
  local cnf="${WORK_DIR}/${name}.cnf"
  cat >"$cnf" <<EOF
[req]
distinguished_name = dn
x509_extensions = v3_ca
prompt = no

[dn]
CN = ${cn}

[v3_ca]
basicConstraints = critical,CA:TRUE
keyUsage = critical,keyCertSign,cRLSign
subjectKeyIdentifier = hash
EOF
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:prime256v1 \
    -out "${PKI_DIR}/${name}.key" 2>/dev/null
  openssl req -new -x509 -sha256 -days "$CA_DAYS" \
    -key "${PKI_DIR}/${name}.key" \
    -config "$cnf" \
    -out "${PKI_DIR}/${name}.crt" 2>/dev/null
}

issue_leaf() {
  local name="$1"
  local cn="$2"
  local ca_name="$3"
  local eku="$4"
  local san="$5"
  local cnf="${WORK_DIR}/${name}.cnf"
  local ext="${WORK_DIR}/${name}.ext"
  local csr="${WORK_DIR}/${name}.csr"

  cat >"$cnf" <<EOF
[req]
distinguished_name = dn
prompt = no

[dn]
CN = ${cn}
EOF

  cat >"$ext" <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=${eku}
subjectAltName=${san}
EOF

  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:prime256v1 \
    -out "${PKI_DIR}/${name}.key" 2>/dev/null
  openssl req -new -sha256 \
    -key "${PKI_DIR}/${name}.key" \
    -config "$cnf" \
    -out "$csr" 2>/dev/null
  openssl x509 -req -sha256 -days "$LEAF_DAYS" \
    -in "$csr" \
    -CA "${PKI_DIR}/${ca_name}.crt" \
    -CAkey "${PKI_DIR}/${ca_name}.key" \
    -CAcreateserial \
    -CAserial "${WORK_DIR}/${ca_name}.srl" \
    -extfile "$ext" \
    -out "${PKI_DIR}/${name}.crt" 2>/dev/null
}

# 1. Three independent root CAs (CP explicitly rejects shared worker-ca / bridge-client-ca keys).
gen_ca "admission-ca" "agent-platform-paseo-admission-ca"
gen_ca "worker-ca" "agent-platform-worker-bridge-ca"
gen_ca "bridge-client-ca" "agent-platform-bridge-client-ca"

# 2. CP admission server leaf (:8091) — DNS SANs for control-plane Service.
issue_leaf "cp-admission" "control-plane.${NAMESPACE}.svc" "admission-ca" "serverAuth" \
  "DNS:control-plane,DNS:control-plane.${NAMESPACE},DNS:control-plane.${NAMESPACE}.svc,DNS:control-plane.${NAMESPACE}.svc.cluster.local"

# 3. Paseo Central admission client leaf — exact single SPIFFE URI SAN + clientAuth.
issue_leaf "central-admission" "paseo-central-admission" "admission-ca" "clientAuth" \
  "URI:spiffe://agent-platform/paseo-admission/central"

# 4. Paseo Central WorkerOps/HTTPS listener leaf (:6767) — matches CP's paseo-workerops.<domain> SNI.
issue_leaf "central-listener" "paseo-workerops.${DOMAIN}" "admission-ca" "serverAuth" \
  "DNS:paseo-workerops.${DOMAIN},DNS:paseo-central,DNS:paseo-central.${NAMESPACE},DNS:paseo-central.${NAMESPACE}.svc,DNS:paseo-central.${NAMESPACE}.svc.cluster.local"

# 5. CP Worker Bridge probe client leaf — exact single SPIFFE URI SAN + clientAuth, signed by bridge-client-ca.
issue_leaf "worker-probe" "cp-worker-bridge-probe" "bridge-client-ca" "clientAuth" \
  "URI:spiffe://agent-platform/worker-bridge/central"

# 6. Paseo Central Worker Bridge client leaf — separate key pair, exact single SPIFFE URI SAN + clientAuth.
issue_leaf "central-bridge" "paseo-central-worker-bridge" "bridge-client-ca" "clientAuth" \
  "URI:spiffe://agent-platform/worker-bridge/central"

b64() {
  base64 <"$1" | tr -d '\r\n'
}

cat >"${STAGE_DIR}/secrets.yaml" <<EOF
# Generated by deploy/self-hosted/bootstrap-certs.sh for namespace=${NAMESPACE}, domain=${DOMAIN}.
# DO NOT COMMIT THIS FILE TO GIT. Apply directly to your cluster:
#   kubectl apply -f <this-file>
apiVersion: v1
kind: Secret
metadata:
  name: paseo-cp-admission
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
type: Opaque
data:
  ca.crt: $(b64 "${PKI_DIR}/admission-ca.crt")
  tls.crt: $(b64 "${PKI_DIR}/cp-admission.crt")
  tls.key: $(b64 "${PKI_DIR}/cp-admission.key")
---
apiVersion: v1
kind: Secret
metadata:
  name: paseo-central-admission
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
type: Opaque
data:
  ca.crt: $(b64 "${PKI_DIR}/admission-ca.crt")
  tls.crt: $(b64 "${PKI_DIR}/central-admission.crt")
  tls.key: $(b64 "${PKI_DIR}/central-admission.key")
---
apiVersion: v1
kind: Secret
metadata:
  name: paseo-central-listener
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
type: Opaque
data:
  tls.crt: $(b64 "${PKI_DIR}/central-listener.crt")
  tls.key: $(b64 "${PKI_DIR}/central-listener.key")
---
apiVersion: v1
kind: Secret
metadata:
  name: paseo-worker-ca
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
type: Opaque
data:
  tls.crt: $(b64 "${PKI_DIR}/worker-ca.crt")
  tls.key: $(b64 "${PKI_DIR}/worker-ca.key")
---
apiVersion: v1
kind: Secret
metadata:
  name: paseo-worker-probe
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
type: Opaque
data:
  ca.crt: $(b64 "${PKI_DIR}/bridge-client-ca.crt")
  tls.crt: $(b64 "${PKI_DIR}/worker-probe.crt")
  tls.key: $(b64 "${PKI_DIR}/worker-probe.key")
---
apiVersion: v1
kind: Secret
metadata:
  name: paseo-central-bridge
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
type: Opaque
data:
  worker-ca.pem: $(b64 "${PKI_DIR}/worker-ca.crt")
  client.pem: $(b64 "${PKI_DIR}/central-bridge.crt")
  client.key: $(b64 "${PKI_DIR}/central-bridge.key")
EOF

# Remove intermediate work files and publish atomically into a brand-new output directory.
rm -rf "$WORK_DIR"
mkdir -p "$(dirname "$OUT_DIR")"
if ! mkdir "$OUT_DIR" 2>/dev/null; then
  echo "Error: output path already exists (refusing to overwrite): $OUT_DIR" >&2
  exit 1
fi
cp -R "${STAGE_DIR}/." "$OUT_DIR/"

cat <<EOF
Generated AgentPlatform mTLS Secrets in: ${OUT_DIR}
  Namespace: ${NAMESPACE}
  Domain:    ${DOMAIN}
  Manifest:  ${OUT_DIR}/secrets.yaml
  Raw PEMs:  ${OUT_DIR}/pki/

Next steps:
  1. Ensure namespace "${NAMESPACE}" exists (e.g. kubectl apply -f deploy/self-hosted/base/namespace.yaml).
  2. Apply mTLS Secrets: kubectl apply -f "${OUT_DIR}/secrets.yaml"
  3. Keep "${OUT_DIR}" OUTSIDE Git and remove it once stored in your secret vault.

WARNING: This bootstrap creates NEW trust roots (3 independent CAs).
Do NOT use it to rotate or overwrite Secrets on an existing cluster with running Workers.
EOF
