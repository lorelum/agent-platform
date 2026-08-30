#!/usr/bin/env bash
# ============================================================
# apply.sh —— 按顺序部署 happy-codex 整套
# 用法:
#   ./apply.sh all     部署全部（secrets + happy-server + cloudflared + codex worker）
#   ./apply.sh infra   只部署中继（secrets + happy-server + cloudflared）
#   ./apply.sh 1x      部署 1 个测试 worker
#   ./apply.sh 5x      部署 5 个 worker（读取 deploy/users.txt）
#   ./apply.sh status  查看状态
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
DEPLOY="$(cd "${SELF}/.." && pwd)"
MANIFESTS="${DEPLOY}/manifests"
USERS="${DEPLOY}/users.txt"
KUBECTL="${KUBECTL:-kubectl}"
TARGET="${1:-all}"

case "${TARGET}" in
  infra)
    echo ">> 部署中继组件..."
    "${KUBECTL}" apply -f "${MANIFESTS}/secrets.yaml"
    "${KUBECTL}" apply -f "${MANIFESTS}/happy-server.yaml"
    "${KUBECTL}" apply -f "${MANIFESTS}/cloudflared.yaml"
    ;;
  1x)
    echo ">> 部署 1 个测试 worker..."
    "${KUBECTL}" apply -f "${MANIFESTS}/codex-worker.yaml"
    ;;
  5x)
    echo ">> 读取 users.txt，部署 5 个 worker..."
    if [ ! -f "${USERS}" ]; then
      echo "缺少 ${USERS}（从 users.txt.example 复制并填真实用户名）"; exit 1
    fi
    while IFS= read -r name; do
      [ -z "$name" ] && continue
      echo "   - worker: ${name}"
    done < "${USERS}"
    "${KUBECTL}" apply -f "${MANIFESTS}/codex-worker-5x.yaml"
    ;;
  all)
    "${SELF}/apply.sh" infra
    "${SELF}/apply.sh" 5x
    ;;
  status)
    echo ">> happy-server:"; "${KUBECTL}" get pods -l app=happy-server -o wide
    echo ">> cloudflared:"; "${KUBECTL}" get pods -l app=cloudflared -o wide
    echo ">> codex-workers:"; "${KUBECTL}" get pods -l app=codex-worker -o wide
    echo ">> PVCs:"; "${KUBECTL}" get pvc -l app=codex-worker
    ;;
  *)
    echo "用法: $0 {all|infra|1x|5x|status}"
    exit 1
    ;;
esac

echo ">> 完成。"
