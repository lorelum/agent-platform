#!/usr/bin/env bash
# ==============================================================================
# Non-destructive mTLS certificate bootstrap for AP Sandbox (Slice A2 / #578).
#
# Generates TWO independent ECDSA P-256 root CAs completely isolated from
# existing Worker Bridge / Paseo CAs (`paseo-*`):
#   1. Sandbox Server Signing CA -> Secret `sandbox-server-ca` (CP namespace)
#   2. Sandbox Client CA + CP client leaf -> Secret `sandbox-cp-client` (CP namespace)
#
# Pod instance server Secrets (`sbx-<sandboxId>-tls`) are dynamically issued by
# control-plane per Sandbox and contain ONLY the instance leaf/key + public
# `client-ca.crt` (CP client private key NEVER enters any Sandbox Pod).
#
# Refuses to overwrite an existing <output-dir>. Never modifies existing cluster
# Secrets or Worker Bridge CAs.
# ==============================================================================
set -euo pipefail
umask 077

CP_NAMESPACE="agent-platform"
CA_DAYS="3650"
LEAF_DAYS="365"

usage() {
  cat <<'EOF'
Usage: bootstrap-sandbox-certs.sh [OPTIONS] <output-dir>

Options:
  --cp-namespace <ns>   Control-plane Kubernetes namespace (default: agent-platform)
  --ca-days <days>      Root CA validity in days (default: 3650, min: 2)
  --leaf-days <days>    CP client leaf validity in days (default: 365)
  -h, --help            Show this help message

Example:
  bash deploy/self-hosted/sandbox/bootstrap-sandbox-certs.sh \
    --cp-namespace agent-platform \
    /tmp/ap-sandbox-certs
EOF
}

OUT_DIR=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --cp-namespace)
      [[ $# -ge 2 ]] || { echo "Error: --cp-namespace requires a value" >&2; exit 1; }
      CP_NAMESPACE="$2"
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

if [[ ! "$CP_NAMESPACE" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || (( ${#CP_NAMESPACE} > 63 )); then
  echo "Error: invalid Kubernetes namespace (must be DNS-1123 label): $CP_NAMESPACE" >&2
  exit 1
fi

if [[ ! "$CA_DAYS" =~ ^[1-9][0-9]*$ ]] || [[ ! "$LEAF_DAYS" =~ ^[1-9][0-9]*$ ]]; then
  echo "Error: --ca-days and --leaf-days must be positive integers" >&2
  exit 1
fi

if (( CA_DAYS < 2 )); then
  echo "Error: --ca-days must be at least 2 (CP requires Server CA NotAfter > now + 24h)" >&2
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

issue_cp_client_leaf() {
  local cnf="${WORK_DIR}/cp-client.cnf"
  local ext="${WORK_DIR}/cp-client.ext"
  local csr="${WORK_DIR}/cp-client.csr"
  cat >"$cnf" <<'EOF'
[req]
distinguished_name = dn
prompt = no

[dn]
CN = ap-sandbox-control-plane
EOF
  cat >"$ext" <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=URI:spiffe://agent-platform/sandbox/control-plane
EOF
  openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:prime256v1 \
    -out "${PKI_DIR}/sandbox-cp-client.key" 2>/dev/null
  openssl req -new -sha256 \
    -key "${PKI_DIR}/sandbox-cp-client.key" \
    -config "$cnf" \
    -out "$csr" 2>/dev/null
  openssl x509 -req -sha256 -days "$LEAF_DAYS" \
    -in "$csr" \
    -CA "${PKI_DIR}/sandbox-client-ca.crt" \
    -CAkey "${PKI_DIR}/sandbox-client-ca.key" \
    -CAcreateserial \
    -CAserial "${WORK_DIR}/sandbox-client-ca.srl" \
    -extfile "$ext" \
    -out "${PKI_DIR}/sandbox-cp-client.crt" 2>/dev/null
}

# Two independent root CAs (CP explicitly rejects shared keys).
gen_ca "sandbox-server-ca" "agent-platform-sandbox-server-ca"
gen_ca "sandbox-client-ca" "agent-platform-sandbox-client-ca"
issue_cp_client_leaf

b64() {
  base64 <"$1" | tr -d '\r\n'
}

cat >"${STAGE_DIR}/sandbox-secrets.yaml" <<EOF
# Generated by deploy/self-hosted/sandbox/bootstrap-sandbox-certs.sh for cp-namespace=${CP_NAMESPACE}.
# DO NOT COMMIT THIS FILE TO GIT. Apply on initial bootstrap with create (never overwrite existing CA):
#   kubectl create -f <this-file>
apiVersion: v1
kind: Secret
metadata:
  name: sandbox-server-ca
  namespace: ${CP_NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
    app.kubernetes.io/component: sandbox-trust
type: Opaque
data:
  tls.crt: $(b64 "${PKI_DIR}/sandbox-server-ca.crt")
  tls.key: $(b64 "${PKI_DIR}/sandbox-server-ca.key")
---
apiVersion: v1
kind: Secret
metadata:
  name: sandbox-cp-client
  namespace: ${CP_NAMESPACE}
  labels:
    app.kubernetes.io/part-of: agent-platform
    app.kubernetes.io/component: sandbox-trust
type: Opaque
data:
  ca.crt: $(b64 "${PKI_DIR}/sandbox-client-ca.crt")
  tls.crt: $(b64 "${PKI_DIR}/sandbox-cp-client.crt")
  tls.key: $(b64 "${PKI_DIR}/sandbox-cp-client.key")
EOF

rm -rf "$WORK_DIR"
mkdir -p "$(dirname "$OUT_DIR")"
if ! mkdir "$OUT_DIR" 2>/dev/null; then
  echo "Error: output path already exists (refusing to overwrite): $OUT_DIR" >&2
  exit 1
fi
cp -R "${STAGE_DIR}/." "$OUT_DIR/"

cat <<EOF
Generated AP Sandbox mTLS Secrets in: ${OUT_DIR}
  CP Namespace: ${CP_NAMESPACE}
  Manifest:     ${OUT_DIR}/sandbox-secrets.yaml
  Raw PEMs:     ${OUT_DIR}/pki/

Next steps:
  1. Ensure CP namespace "${CP_NAMESPACE}" exists.
  2. Create Sandbox CP Secrets (independent of Worker Bridge paseo-* Secrets; use create to avoid overwriting existing CA):
       kubectl create -f "${OUT_DIR}/sandbox-secrets.yaml"
  3. Keep "${OUT_DIR}" OUTSIDE Git and securely delete it once applied/stored in your secret vault:
       rm -rf "${OUT_DIR}"

WARNING: This script creates NEW Sandbox trust roots.
Do NOT overwrite Secrets on a cluster with active Sandbox Pods without draining first.
EOF
