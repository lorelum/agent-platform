#!/usr/bin/env bash
# Locate a successful main image publication with the tag's platform inputs.
set -euo pipefail

commit=$(git rev-parse HEAD)
source=$commit
api="repos/${GITHUB_REPOSITORY}/actions"
while :; do
  scope=$(git diff --no-renames --name-only -z "$source" "$commit" | bash scripts/ci-scope.sh)
  if [[ "$scope" == *'platform=true' ]]; then
    break
  fi
  runs=$(timeout 30s gh api --paginate \
    "${api}/workflows/ci.yml/runs?branch=main&event=push&head_sha=${source}&status=success&per_page=100" \
    --jq '.workflow_runs[].id')
  for run in $runs; do
    published=$(timeout 30s gh api --paginate "${api}/runs/${run}/jobs?filter=all&per_page=100" \
      --jq '.jobs[] | select(.name == "build & push images (main)" and .conclusion == "success") | .id')
    if [[ -n "$published" ]]; then
      echo ">> Release commit ${commit} uses image publication ${source} (main run ${run})"
      echo "SHORT_SHA=${source:0:7}" >> "$GITHUB_ENV"
      exit 0
    fi
  done
  if ! source=$(git rev-parse --verify --quiet "$source^1"); then
    break
  fi
done

echo '::error::No successful main image publication with the platform inputs of this release commit.'
exit 1
