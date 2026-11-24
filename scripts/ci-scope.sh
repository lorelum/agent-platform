#!/usr/bin/env bash
# Classify NUL-delimited paths (git diff --name-only --no-renames -z).
set -euo pipefail

custom=false
platform=false
while IFS= read -r -d '' path; do
  case "$path" in
    # Public assets and Go embed directories are inputs even if their files end in .md.
    web/public/*|internal/native/codex/defaults/*|internal/native/paseo/defaults/*) platform=true ;;
    docs/*|*.md) ;;
    agents/custom-agent/*|packages/tool-contract/*|packages/workflow-contract/*|packages/tools/*) custom=true ;;
    .github/workflows/ci.yml|.github/workflows/ci-ready.yml|scripts/ci-scope.sh)
      custom=true
      platform=true
      ;;
    *) platform=true ;;
  esac
done
printf 'custom=%s\nplatform=%s\n' "$custom" "$platform"
