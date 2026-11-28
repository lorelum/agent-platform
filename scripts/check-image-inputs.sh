#!/usr/bin/env bash
# verify 过滤器用路径模式决定"重建还是复用前驱 sha tag"；漏配进镜像的输入
# 会导致 alias 把旧内容标成新提交（CI 全绿、产物错，#296）。本脚本机器验证两个
# Go 镜像过滤器的完备性方向：只守"排除项仍然成立"，正向模式保持粗粒度
# （cmd/**、internal/**），不随文件增减而维护。
#
#  - control-plane：二进制不得依赖 internal/gateway
#    （verify 用 '!internal/gateway/**' 排除它；cmd/llm-gateway 是 main 包，
#    本来就不可被 import，无需检查）
#  - llm-gateway：仓内依赖必须只有 internal/gateway；新增对其它 internal 包的
#    依赖必须同步改 verify 过滤器（go.mod/go.sum 变更已触发重建，无需检查）
# 用传递闭包（go list -deps）：凡进二进制的都算镜像输入。
set -euo pipefail
cd "$(dirname "$0")/.."

fail=0

cp_leak=$(go list -f '{{ join .Deps "\n" }}' ./cmd/control-plane \
  | grep '^github\.com/lorelum/agent-platform/internal/gateway$' || true)
if [ -n "$cp_leak" ]; then
  echo "control-plane 依赖了 internal/gateway：verify 的 '!internal/gateway/**' 排除不再成立，请同步改 ci.yml 过滤器"
  fail=1
fi

gw_extra=$(go list -f '{{ join .Deps "\n" }}' ./cmd/llm-gateway \
  | grep '^github\.com/lorelum/agent-platform/internal/' \
  | grep -v '^github\.com/lorelum/agent-platform/internal/gateway$' || true)
if [ -n "$gw_extra" ]; then
  echo "llm-gateway 新增了仓内依赖（verify 只覆盖 internal/gateway + go.mod/go.sum），请同步改 ci.yml 过滤器："
  echo "$gw_extra"
  fail=1
fi

# resident-worker: workers/resident/** + workers/ops-runtime/**;
# codex-assets: agents/codex/resident/**; omp-assets: agents/omp/{resident,custom-agent}/**.
# COPY inputs must stay inside these roots; the shared base must not install Codex.
# Parse COPY sources so a cross-owner move cannot silently reuse a stale sha image.
python3 - <<'PY'
from fnmatch import fnmatchcase
import json
from pathlib import Path
import shlex

inputs = {
    "workers/resident/Dockerfile": ("workers/resident/", "workers/ops-runtime/"),
    "agents/codex/resident/Dockerfile": ("agents/codex/resident/",),
    "agents/omp/resident/Dockerfile": ("agents/omp/resident/", "agents/omp/custom-agent/"),
}
for filename, roots in inputs.items():
    for line in Path(filename).read_text().splitlines():
        if not line.lstrip().upper().startswith("COPY "):
            continue
        words = shlex.split(line, comments=True)
        if not words or words[0].upper() != "COPY" or any(w.startswith("--from=") for w in words):
            continue
        sources = [w for w in words[1:] if not w.startswith("--")][:-1]
        for source in sources:
            if not source.startswith(roots):
                raise SystemExit(f"{filename}: COPY {source} is outside its CI input filters {roots}")

# Each resident target must see every COPY input inherited from its build stages.
workflow = Path(".github/workflows/ci.yml").read_text()
filters = {}
for target in ("resident-worker", "paseo-central", "paseo-resident"):
    lines = iter(workflow.split(f"            {target}:\n", 1)[1].splitlines())
    patterns = []
    for line in lines:
        line = line.strip()
        if line.startswith("- "):
            patterns.append(shlex.split(line[2:])[0])
        elif not line.startswith("#"):
            break
    filters[target] = patterns

stages = {}
for line in Path("workers/resident/Dockerfile").read_text().splitlines():
    if not line.upper().startswith(("FROM ", "COPY ")):
        continue
    words = shlex.split(line, comments=True)
    if words[0].upper() == "FROM":
        stage = set(stages.get(words[-3], ()))
        stages[words[-1]] = stage
    elif words[0].upper() == "COPY":
        parent = next((word[7:] for word in words if word.startswith("--from=")), None)
        if parent:
            stage.update(stages[parent])
        else:
            for source in [word for word in words[1:] if not word.startswith("--")][:-1]:
                path = Path(source)
                if path.is_dir():
                    stage.update(p.as_posix() for p in path.rglob("*") if p.is_file())
                else:
                    stage.add(source)

for target, patterns in filters.items():
    for source in sorted(stages[target]):
        included = any(fnmatchcase(source, pattern) for pattern in patterns if not pattern.startswith("!"))
        excluded = any(fnmatchcase(source, pattern[1:]) for pattern in patterns if pattern.startswith("!"))
        if not included or excluded:
            raise SystemExit(f"{target}: COPY input {source} is outside its CI filter")

base = json.loads(Path("workers/resident/package-lock.json").read_text())
assets = json.loads(Path("agents/codex/resident/package-lock.json").read_text())
if any(name.startswith("node_modules/@openai/codex") for name in base["packages"]):
    raise SystemExit("resident-worker must not install Codex")
if any(name.startswith("node_modules/@getpaseo/") for name in assets["packages"]):
    raise SystemExit("codex-assets must not duplicate Paseo")
PY

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "image input 边界检查通过"