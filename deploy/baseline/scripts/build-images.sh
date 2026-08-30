#!/usr/bin/env bash
# ============================================================
# 构建 happy-server 与 codex-worker 镜像，并 push 到私有 registry
# 用法: ./scripts/build-images.sh
# 需要: happy 仓库源码（脚本自动 clone --depth 1 到 deploy/happy-src，已 gitignore）
# 需要: docker login 到你的 registry
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
DEPLOY="$(cd "${SELF}/.." && pwd)"

# ===== 修改这里 =====
REGISTRY="${REGISTRY:-local}"
HAPPY_SRC="${HAPPY_SRC:-${DEPLOY}/happy-src}"        # happy 仓库源码目录
HAPPY_REPO="${HAPPY_REPO:-https://github.com/slopus/happy.git}"
HAPPY_TAG="${HAPPY_TAG:-main}"
# ====================

echo ">> 准备 happy 源码 (${HAPPY_SRC})..."
if [ ! -f "${HAPPY_SRC}/package.json" ]; then
  git clone --depth 1 --branch "${HAPPY_TAG}" "${HAPPY_REPO}" "${HAPPY_SRC}"
fi

echo ">> 构建 happy-server 镜像..."
docker build -f "${DEPLOY}/Dockerfile.happy-server" -t "${REGISTRY}/happy-server:latest" "${HAPPY_SRC}"

echo ">> 构建 codex-worker 镜像..."
docker build -f "${DEPLOY}/Dockerfile.codex-worker" -t "${REGISTRY}/codex-worker:latest" "${DEPLOY}"

echo ">> push..."
docker push "${REGISTRY}/happy-server:latest"
docker push "${REGISTRY}/codex-worker:latest"

echo
echo "完成。请把 manifests 里的 image 改成:"
echo "  ${REGISTRY}/happy-server:latest"
echo "  ${REGISTRY}/codex-worker:latest"
