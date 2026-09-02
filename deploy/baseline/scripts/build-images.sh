#!/usr/bin/env bash
# ============================================================
# build-images.sh —— 本地开发用途：构建并推送基线镜像到 GHCR
# 正式镜像流 = CI（AP-08 D4：VPS 只 pull，不构建）
# 需要: docker login ghcr.io（具 write:packages 权限的 PAT）
# 用法: TAG=main ./scripts/build-images.sh
# ============================================================
set -euo pipefail

SELF="$(cd "$(dirname "$0")" && pwd)"
BASELINE="$(cd "${SELF}/.." && pwd)"

REGISTRY="${REGISTRY:-ghcr.io/lorelum/agent-platform}"
TAG="${TAG:-main}"
# happy 源码 pin（与 CI 的 env HAPPY_SHA 保持一致）
# 08A 构建源已随 VPS 清理；此为按部署时间反推重构的 08A 时点 main
# （deploy AGE 12d → git rev-list --before 2026-08-19），源码树与 Dockerfile 对齐
HAPPY_SHA="eb980a5c9eea25b1c145c06cd6241a0a365c2b6d"
HAPPY_REPO="${HAPPY_REPO:-https://github.com/slopus/happy.git}"
HAPPY_SRC="${HAPPY_SRC:-${BASELINE}/happy-src}"   # 已 gitignore

echo ">> 准备 happy 源码 @ ${HAPPY_SHA} (${HAPPY_SRC})..."
if [ ! -f "${HAPPY_SRC}/package.json" ]; then
  git clone "${HAPPY_REPO}" "${HAPPY_SRC}"
  git -C "${HAPPY_SRC}" checkout --quiet "${HAPPY_SHA}"
fi

echo ">> 构建 codex-worker..."
docker build -f "${BASELINE}/Dockerfile.codex-worker" \
  -t "${REGISTRY}/codex-worker:${TAG}" "${BASELINE}"

echo ">> 构建 llm-gateway..."
docker build -f "${BASELINE}/Dockerfile.llm-gateway" \
  -t "${REGISTRY}/llm-gateway:${TAG}" "${BASELINE}"

echo ">> 构建 happy-server..."
docker build -f "${BASELINE}/Dockerfile.happy-server" \
  -t "${REGISTRY}/happy-server:${TAG}" "${HAPPY_SRC}"

echo ">> push..."
docker push "${REGISTRY}/codex-worker:${TAG}"
docker push "${REGISTRY}/llm-gateway:${TAG}"
docker push "${REGISTRY}/happy-server:${TAG}"

echo ">> 完成: ${REGISTRY}/{codex-worker,llm-gateway,happy-server}:${TAG}"
