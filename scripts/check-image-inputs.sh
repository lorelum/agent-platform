#!/usr/bin/env bash
# verify 过滤器用路径模式决定"重建还是复用前驱 sha tag"；漏配进镜像的输入
# 会导致 alias 把旧内容标成新提交（CI 全绿、产物错，#296）。本脚本机器验证各
# Go 镜像与共享运行定义的仓内依赖边界，依赖枚举失败时直接报错。
#
#  - control-plane：按 Linux/CGO_ENABLED=0 检查，仓内依赖必须落在 internal/controlplane/**、
#    internal/workercontract/** 与 contracts/agent-run/v1，禁止依赖 gateway 或 workerbridge
#  - llm-gateway：按 Linux/CGO_ENABLED=0 检查，仓内依赖必须只有 internal/gateway；新增对其它 internal 包的
#    依赖必须同步改 verify 过滤器（go.mod/go.sum 变更已触发重建，无需检查）
#  - worker-bridge：按 Linux/CGO_ENABLED=0 检查，仅允许 workerbridge/workercontract/contracts/agent-run/v1
#  - workercontract：按 Linux/CGO_ENABLED=0 检查，仅允许标准库、同目录定义与 contracts/agent-run/v1
# 用传递闭包（go list -deps）：凡进二进制的都算镜像输入。
set -euo pipefail
cd "$(dirname "$0")/.."

fail=0

if ! cp_deps=$(GOOS=linux CGO_ENABLED=0 go list -f '{{ join .Deps "\n" }}' ./cmd/control-plane); then
  echo "control-plane 依赖闭包查询失败" >&2
  exit 1
fi
cp_extra=$(printf '%s\n' "$cp_deps" \
  | grep '^github\.com/lorelum/agent-platform/' \
  | grep -Ev '^github\.com/lorelum/agent-platform/(contracts/agent-run/v1|internal/controlplane(/.*)?|internal/workercontract(/.*)?)$' || true)
if [ -n "$cp_extra" ]; then
  echo "control-plane 新增了未放行的仓内依赖（仅允许 internal/controlplane、internal/workercontract 与 contracts/agent-run/v1）："
  echo "$cp_extra"
  fail=1
fi

if ! gw_deps=$(GOOS=linux CGO_ENABLED=0 go list -f '{{ join .Deps "\n" }}' ./cmd/llm-gateway); then
  echo "llm-gateway 依赖闭包查询失败" >&2
  exit 1
fi
gw_extra=$(printf '%s\n' "$gw_deps" \
  | grep '^github\.com/lorelum/agent-platform/' \
  | grep -Ev '^github\.com/lorelum/agent-platform/internal/gateway(/.*)?$' || true)
if [ -n "$gw_extra" ]; then
  echo "llm-gateway 新增了仓内依赖（verify 只覆盖 internal/gateway + go.mod/go.sum），请同步改 ci.yml 过滤器："
  echo "$gw_extra"
  fail=1
fi

if ! bridge_deps=$(GOOS=linux CGO_ENABLED=0 go list -f '{{ join .Deps "\n" }}' ./cmd/worker-bridge); then
  echo "worker-bridge 依赖闭包查询失败" >&2
  exit 1
fi
bridge_extra=$(printf '%s\n' "$bridge_deps" \
  | grep '^github\.com/lorelum/agent-platform/' \
  | grep -Ev '^github\.com/lorelum/agent-platform/(contracts/agent-run/v1|internal/workerbridge(/.*)?|internal/workercontract(/.*)?)$' || true)
if [ -n "$bridge_extra" ]; then
  echo "worker-bridge 新增了仓内依赖（resident-worker 仅允许 workerbridge/workercontract 输入），请同步检查 Dockerfile 与 ci.yml 过滤器："
  echo "$bridge_extra"
  fail=1
fi

if ! contract_deps=$(GOOS=linux CGO_ENABLED=0 go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./internal/workercontract/...); then
  echo "workercontract 依赖闭包查询失败" >&2
  exit 1
fi
contract_extra=$(printf '%s\n' "$contract_deps" \
  | grep -v '^$' \
  | grep -Ev '^github\.com/lorelum/agent-platform/(contracts/agent-run/v1|internal/workercontract(/.*)?)$' || true)
if [ -n "$contract_extra" ]; then
  echo "workercontract 仅允许依赖标准库、同目录定义与 contracts/agent-run/v1："
  echo "$contract_extra"
  fail=1
fi

# resident-worker: workers/resident/** + workers/ops-runtime/** and bridge Go inputs;
# codex-assets: agents/codex/resident/**; omp-assets: agents/omp/resident/** and the shared recipe.
# COPY inputs must stay inside these roots; the shared base must not install Codex.
# Parse COPY sources so a cross-owner move cannot silently reuse a stale sha image.
python3 - <<'PY'
import json
import shlex
from pathlib import Path

inputs = {
    "workers/resident/Dockerfile": ("workers/resident/", "workers/ops-runtime/"),
    "agents/codex/resident/Dockerfile": ("agents/codex/resident/",),
    "agents/omp/resident/Dockerfile": ("agents/omp/resident/",),
}
for filename, roots in inputs.items():
    stage = ""
    for line in Path(filename).read_text().splitlines():
        if not line.lstrip().upper().startswith(("FROM ", "COPY ")):
            continue
        words = shlex.split(line, comments=True)
        if words and words[0].upper() == "FROM":
            stage = words[-1] if len(words) > 3 and words[-2].upper() == "AS" else ""
        if not words or words[0].upper() != "COPY" or any(w.startswith("--from=") for w in words):
            continue
        sources = [w for w in words[1:] if not w.startswith("--")][:-1]
        for source in sources:
            if filename == "workers/resident/Dockerfile" and stage == "bridge-builder":
                if source in ("go.mod", "go.sum", "contracts/agent-run/v1/*.go") or source.startswith(
                    ("cmd/worker-bridge/", "internal/workerbridge/", "internal/workercontract/")
                ):
                    continue
            if filename == "agents/omp/resident/Dockerfile" and source == "internal/workercontract/customruntime/custom-runtime.json":
                continue
            if filename == "workers/resident/Dockerfile" and source.startswith("workers/resident/test/"):
                raise SystemExit(f"{filename}: cannot include offline test fixtures in the resident artifact")
            if not source.startswith(roots):
                raise SystemExit(f"{filename}: COPY {source} is outside its CI input filters {roots}")
base = json.loads(Path("workers/ops-runtime/package-lock.json").read_text())
assets = json.loads(Path("agents/codex/resident/package-lock.json").read_text())
if any(name.startswith("node_modules/@openai/codex") for name in base["packages"]):
    raise SystemExit("resident-worker must not install Codex")
if any(name in ("node_modules/@getpaseo/server", "node_modules/@getpaseo/cli") for name in base["packages"]):
    raise SystemExit("resident-worker must not install a local Paseo daemon")
if any(name.startswith("node_modules/@getpaseo/") for name in assets["packages"]):
    raise SystemExit("codex-assets must not duplicate Paseo")
PY

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "image input 边界检查通过"