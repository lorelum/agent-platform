#!/usr/bin/env bash
# Main publication: reuse unchanged direct-parent images by digest; rebuild unavailable ones.
set -euo pipefail

parent_sha=$1
image_repository=$2
images=(control-plane resident-worker paseo-central paseo-resident codex-assets omp-assets llm-gateway-v2 pi-runtime)
changed=("$CONTROL_PLANE_CHANGED" "$RESIDENT_CHANGED" "$PASEO_CENTRAL_CHANGED" "$PASEO_RESIDENT_CHANGED" "$CODEX_CHANGED" "$OMP_CHANGED" "$GATEWAY_CHANGED" "$PI_CHANGED")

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
  echo ">> build ${images[$i]}=${build}"
  printf 'build-%s=%s\nsource-%s=%s\n' "${images[$i]}" "$build" "${images[$i]}" "$source" >> "$GITHUB_OUTPUT"
done
