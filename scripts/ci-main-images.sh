#!/usr/bin/env bash
# Main publication: reuse unchanged direct-parent images by digest; rebuild unavailable ones.
set -euo pipefail

parent_sha=$1
image_repository=$2
single_image=${3:-}
single_changed=${4:-}

require_bool() {
  local name=$1 value=${2:-}
  if [[ "$value" != true && "$value" != false ]]; then
    echo "Missing or invalid boolean change flag: ${name}=${value}" >&2
    exit 1
  fi
}

if [[ -n "$single_image" ]]; then
  require_bool "${single_image}_CHANGED" "$single_changed"
  images=("$single_image")
  changed=("$single_changed")
else
  require_bool CONTROL_PLANE_CHANGED "${CONTROL_PLANE_CHANGED:-}"
  require_bool RESIDENT_CHANGED "${RESIDENT_CHANGED:-}"
  require_bool GATEWAY_CHANGED "${GATEWAY_CHANGED:-}"
  require_bool PI_CHANGED "${PI_CHANGED:-}"

  images=(control-plane resident-worker)
  changed=("$CONTROL_PLANE_CHANGED" "$RESIDENT_CHANGED")

  manifest_entries=$(python3 scripts/resident_agents.py id-image)
  while IFS=$'\t' read -r agent_id image_name; do
    [[ -n "$agent_id" ]] || continue
    env_var="${agent_id^^}"
    env_var="${env_var//-/_}_CHANGED"
    flag=${!env_var:-}
    require_bool "$env_var" "$flag"
    images+=("$image_name")
    changed+=("$flag")
  done <<< "$manifest_entries"

  images+=(llm-gateway-v2 pi-runtime)
  changed+=("$GATEWAY_CHANGED" "$PI_CHANGED")
fi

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
