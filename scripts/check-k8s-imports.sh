#!/usr/bin/env bash
# issue #81：internal/controlplane/adapters/kubernetes 树是唯一允许直接 import k8s.io/* 的位置（cmd 与
# 上层业务包均不得直接依赖 client-go；测试文件的 import 同样受检）。
#
# 检查各 Go package 的直接 imports（go list -test 变体覆盖 _test.go），
# 不用传递依赖闭包（go list -deps）——依赖 internal/controlplane/adapters/kubernetes 的上层不会因
# 传递闭包里出现 k8s.io/* 被误判。
set -euo pipefail
cd "$(dirname "$0")/.."

if ! k8s_imports=$(go list -test -f '{{.ImportPath}} {{join .Imports " "}}' ./...); then
  echo "k8s.io import 边界检查失败：go list 执行出错" >&2
  exit 1
fi

violations=$(printf '%s\n' "$k8s_imports" \
  | grep -E '(^| )k8s\.io/' \
  | grep -Ev '^github\.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes(/[^ ]*|_test)?( |$)' \
  || true)

if [ -n "$violations" ]; then
  echo "k8s.io import 边界违规（仅 internal/controlplane/adapters/kubernetes 可直接 import k8s.io/*）："
  echo "$violations"
  exit 1
fi
echo "k8s.io import 边界检查通过"
