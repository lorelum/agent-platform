#!/usr/bin/env bash
# issue #81：internal/k8s 是仓库唯一允许直接 import k8s.io/* 的包（cmd 与
# 上层业务包均不得直接依赖 client-go；测试文件的 import 同样受检）。
#
# 检查各 Go package 的直接 imports（go list -test 变体覆盖 _test.go），
# 不用传递依赖闭包（go list -deps）——依赖 internal/k8s 的上层不会因
# 传递闭包里出现 k8s.io/* 被误判。
set -euo pipefail
cd "$(dirname "$0")/.."

violations=$(go list -test -f '{{.ImportPath}} {{join .Imports " "}}' ./... 2>/dev/null \
  | grep -E '(^| )k8s\.io/' \
  | grep -v '^github\.com/lorelum/agent-platform/internal/k8s' \
  || true)

if [ -n "$violations" ]; then
  echo "k8s.io import 边界违规（仅 internal/k8s 可直接 import k8s.io/*）："
  echo "$violations"
  exit 1
fi
echo "k8s.io import 边界检查通过"
