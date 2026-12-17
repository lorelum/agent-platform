#!/usr/bin/env bash
# PR composition: rebuild changed inputs; reuse only the verified main base SHA by digest.
set -euo pipefail

base_sha=$1
image_repository=$2

require_bool() {
  local name=$1 value=${2:-}
  if [[ "$value" != true && "$value" != false ]]; then
    echo "Missing or invalid boolean change flag: ${name}=${value}" >&2
    exit 1
  fi
}

require_bool RESIDENT_CHANGED "${RESIDENT_CHANGED:-}"
parts=(base)
images=(resident-worker)
changed=("$RESIDENT_CHANGED")

manifest_entries=$(python3 scripts/resident_agents.py id-image)
while IFS=$'\t' read -r agent_id image_name; do
  [[ -n "$agent_id" ]] || continue
  env_var="${agent_id^^}"
  env_var="${env_var//-/_}_CHANGED"
  flag=${!env_var:-}
  require_bool "$env_var" "$flag"
  parts+=("$agent_id")
  images+=("$image_name")
  changed+=("$flag")
done <<< "$manifest_entries"

verified=false
any_unchanged=false
for flag in "${changed[@]}"; do
  if [[ "$flag" == false ]]; then
    any_unchanged=true
    break
  fi
done

if [[ "$any_unchanged" == true ]]; then
  if [[ "$base_sha" =~ ^[0-9a-f]{40}$ ]] &&
    published_sha=$(timeout 30s gh api \
      "repos/${GITHUB_REPOSITORY}/actions/workflows/ci.yml/runs?branch=main&event=push&head_sha=${base_sha}&status=success&per_page=1" \
      --jq '.workflow_runs[0].head_sha // empty') && [[ "$published_sha" == "$base_sha" ]]; then
    verified=true
  else
    echo '::notice::PR base has no verified publication; build the complete resident composition.'
  fi
fi

for i in "${!parts[@]}"; do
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
