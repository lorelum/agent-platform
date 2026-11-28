#!/usr/bin/env bash
# PR composition: rebuild changed inputs; reuse only a successful main base by digest.
set -euo pipefail

base_sha=$1
image_repository=$2
parts=(base paseo-central paseo-resident codex omp)
images=(resident-worker paseo-central paseo-resident codex-assets omp-assets)
changed=("$RESIDENT_CHANGED" "$PASEO_CENTRAL_CHANGED" "$PASEO_RESIDENT_CHANGED" "$CODEX_CHANGED" "$OMP_CHANGED")
verified=false

if [[ " ${changed[*]} " == *" false "* ]]; then
  if published_sha=$(timeout 30s gh api \
    "repos/${GITHUB_REPOSITORY}/actions/workflows/ci.yml/runs?branch=main&event=push&head_sha=${base_sha}&status=success&per_page=1" \
    --jq '.workflow_runs[0].head_sha // empty') && [[ "$published_sha" == "$base_sha" ]]; then
    verified=true
  else
    echo '::notice::Base has no verified main publication; build the complete resident composition.'
  fi
fi

for i in "${!parts[@]}"; do
  case "${parts[$i]}" in
    base) [[ "$STANDALONE_SMOKE" == true ]] || continue ;;
    paseo-central|paseo-resident) [[ "$REMOTE_SMOKE" == true ]] || continue ;;
  esac
  build=true
  image="agent-platform/${images[$i]}:ci"
  if [[ "${changed[$i]}" == false && "$verified" == true ]]; then
    source="${image_repository}/${images[$i]}:sha-${base_sha:0:7}"
    if digest=$(timeout 60s docker buildx imagetools inspect "$source" --format '{{.Manifest.Digest}}') &&
      [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
      image="${image_repository}/${images[$i]}@${digest}"
      timeout 300s docker pull "$image"
      build=false
      echo ">> reuse ${images[$i]} from verified base ${base_sha}: ${image}"
    else
      echo "::notice::Cannot resolve verified ${images[$i]} digest; build it from this checkout."
    fi
  fi
  printf 'build-%s=%s\n%s=%s\n' "${parts[$i]}" "$build" "${parts[$i]}" "$image" >> "$GITHUB_OUTPUT"
done
