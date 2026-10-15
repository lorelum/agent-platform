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
# agents/codex/resident/Dockerfile 的 ts-builder COPY workers/ops-runtime/（#92）——构建上下文
# 必须是仓库根（CI 同款）；baseline 目录不含 Codex 资产，作 context 会构建失败
REPO_ROOT="$(cd "${BASELINE}/../.." && pwd)"

REGISTRY="${REGISTRY:-ghcr.io/lorelum/agent-platform}"
TAG="${TAG:-main}"

echo ">> 构建 codex-worker..."
docker build -f "${REPO_ROOT}/agents/codex/resident/Dockerfile" \
  -t "${REGISTRY}/codex-worker:${TAG}" "${REPO_ROOT}"

echo ">> push..."
docker push "${REGISTRY}/codex-worker:${TAG}"

echo ">> 完成: ${REGISTRY}/codex-worker:${TAG}"
echo ">> 注：llm-gateway（nginx 版）已退役；llm-gateway-v2 为 Go 源码构建，正式流走 CI"
