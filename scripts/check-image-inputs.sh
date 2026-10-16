#!/usr/bin/env bash
# preflight 过滤器用路径模式决定"重建还是复用前驱 sha tag"；漏配进镜像的输入
# 会导致 alias 把旧内容标成新提交（CI 全绿、产物错，#296）。本脚本机器验证两个
# Go 镜像过滤器的完备性方向：只守"排除项仍然成立"，正向模式保持粗粒度
# （cmd/**、internal/**），不随文件增减而维护。
#
#  - control-plane：二进制不得依赖 internal/gateway
#    （preflight 用 '!internal/gateway/**' 排除它；cmd/llm-gateway 是 main 包，
#    本来就不可被 import，无需检查）
#  - llm-gateway：仓内依赖必须只有 internal/gateway；新增对其它 internal 包的
#    依赖必须同步改 preflight 过滤器（go.mod/go.sum 变更已触发重建，无需检查）
# 用传递闭包（go list -deps）：凡进二进制的都算镜像输入。
set -euo pipefail
cd "$(dirname "$0")/.."

fail=0

cp_leak=$(go list -f '{{ join .Deps "\n" }}' ./cmd/control-plane \
  | grep '^github\.com/lorelum/agent-platform/internal/gateway$' || true)
if [ -n "$cp_leak" ]; then
  echo "control-plane 依赖了 internal/gateway：preflight 的 '!internal/gateway/**' 排除不再成立，请同步改 ci.yml 过滤器"
  fail=1
fi

gw_extra=$(go list -f '{{ join .Deps "\n" }}' ./cmd/llm-gateway \
  | grep '^github\.com/lorelum/agent-platform/internal/' \
  | grep -v '^github\.com/lorelum/agent-platform/internal/gateway$' || true)
if [ -n "$gw_extra" ]; then
  echo "llm-gateway 新增了仓内依赖（preflight 只覆盖 internal/gateway + go.mod/go.sum），请同步改 ci.yml 过滤器："
  echo "$gw_extra"
  fail=1
fi

# codex-worker / pi-runtime 的过滤器即 Dockerfile 输入全集（整目录覆盖或逐文件
# 列举），无排除项，无需机器检查；改 Dockerfile COPY 来源时记得同步过滤器。

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "image input 边界检查通过"