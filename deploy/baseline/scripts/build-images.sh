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

echo ">> 构建 codex-worker..."
docker build -f "${BASELINE}/Dockerfile.codex-worker" \
  -t "${REGISTRY}/codex-worker:${TAG}" "${BASELINE}"

echo ">> 构建 llm-gateway..."
docker build -f "${BASELINE}/Dockerfile.llm-gateway" \
  -t "${REGISTRY}/llm-gateway:${TAG}" "${BASELINE}"

echo ">> push..."
docker push "${REGISTRY}/codex-worker:${TAG}"
docker push "${REGISTRY}/llm-gateway:${TAG}"

echo ">> 完成: ${REGISTRY}/{codex-worker,llm-gateway}:${TAG}"
