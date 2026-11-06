#!/usr/bin/env bash
# Main publication: reuse unchanged direct-parent images by digest; rebuild unavailable ones.
set -euo pipefail

parent_sha=$1
image_repository=$2
images=(control-plane resident-worker codex-assets omp-assets llm-gateway-v2 pi-runtime)
changed=("$CONTROL_PLANE_CHANGED" "$RESIDENT_CHANGED" "$CODEX_CHANGED" "$OMP_CHANGED" "$GATEWAY_CHANGED" "$PI_CHANGED")
resident_smoke=false

for i in "${!images[@]}"; do
  build=true
  source=''
  if [[ "${changed[$i]}" == false && "$parent_sha" =~ ^[0-9a-f]{40}$ && "$parent_sha" != 0000000000000000000000000000000000000000 ]]; then
    parent_image="${image_repository}/${images[$i]}:sha-${parent_sha:0:7}"
    if digest=$(timeout 60s docker buildx imagetools inspect "$parent_image" --format '{{.Manifest.Digest}}') &&
      [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
      source="${image_repository}/${images[$i]}@${digest}"
      build=false
      echo ">> reuse ${images[$i]} from direct parent ${parent_sha}: ${source}"
    else
      echo "::notice::Cannot resolve direct-parent ${images[$i]}; build it from this checkout."
    fi
  fi
  if [[ "$build" == true && "${images[$i]}" =~ ^(resident-worker|codex-assets|omp-assets)$ ]]; then
    resident_smoke=true
  fi
  echo ">> build ${images[$i]}=${build}"
  printf 'build-%s=%s\nsource-%s=%s\n' "${images[$i]}" "$build" "${images[$i]}" "$source" >> "$GITHUB_OUTPUT"
done

# Unchanged digests inherit acceptance only from a successful direct-parent main run.
if [[ "$resident_smoke" == false ]]; then
  if verified_sha=$(timeout 30s gh api \
    "repos/${GITHUB_REPOSITORY}/actions/workflows/ci.yml/runs?branch=main&event=push&head_sha=${parent_sha}&status=success&per_page=1" \
    --jq '.workflow_runs[0].head_sha // empty') && [[ "$verified_sha" == "$parent_sha" ]]; then
    echo ">> reuse resident acceptance from successful main ${parent_sha}"
  else
    resident_smoke=true
    echo "::notice::No successful parent acceptance; run the resident smoke."
  fi
fi
printf 'resident-smoke=%s\n' "$resident_smoke" >> "$GITHUB_OUTPUT"
