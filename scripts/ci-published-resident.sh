#!/usr/bin/env bash
# Probe and smoke share exactly the same image references, proof and scope.
set -euo pipefail
phase=$1
dir="$RUNNER_TEMP/resident-proof-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
if [[ "$GITHUB_REF" == refs/heads/main ]]; then
  source_commit=${PROOF_SOURCE_COMMIT:?}
  tag="sha-$SHORT_SHA"
  args=(--record-proof resident-proof.json)
  if [[ "$PLUGIN_MATRIX" == true ]]; then args+=(--plugin-matrix); fi
elif [[ "$GITHUB_REF" == refs/tags/baseline-* ]]; then
  source_commit=${COMMIT_SHA:?}
  tag=${RELEASE_TAG:?}
  args=(--candidate resident-candidate.json --matrix-on-proof-miss)
else
  exit 1
fi

if [[ "$phase" == probe ]]; then
  mkdir -m 700 "$dir"
  bash scripts/ci-fetch-resident-proof.sh "$source_commit" "$dir"
  if [[ ! -f "$dir/resident-proof.json" ]]; then
    echo 'smoke=true' >> "$GITHUB_OUTPUT"
    exit 0
  fi
  args+=(--reuse-only)
elif [[ "$phase" != smoke ]]; then
  exit 1
fi
if [[ -f "$dir/resident-proof.json" ]]; then
  args+=(--reuse-proof "$dir/resident-proof.json" --proof-source-commit "$source_commit")
fi

repo="ghcr.io/$IMAGE_REPOSITORY"
manifest_agents=$(python3 scripts/resident_agents.py id-image)
while IFS=$'\t' read -r agent image; do
  args+=(--agent "$agent=$repo/$image:$tag")
done <<< "$manifest_agents"
status=0
python3 scripts/ci-measure.py "Published resident $phase" \
  python3 workers/resident/test/image-smoke.py "$repo/resident-worker:$tag" "${args[@]}" || status=$?
if [[ "$phase" == probe && "$status" == 42 ]]; then
  echo 'smoke=true' >> "$GITHUB_OUTPUT"
else
  exit "$status"
fi
