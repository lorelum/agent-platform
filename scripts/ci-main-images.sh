#!/usr/bin/env bash
# Usage: ci-main-images.sh BEFORE REPOSITORY IMAGE CHANGED [IMAGE CHANGED ...]
set -euo pipefail
before=$1
repository=$2
shift 2
(( $# > 0 && $# % 2 == 0 )) || exit 1
multiple=false
if (( $# > 2 )); then multiple=true; fi

resolve() {
  local sha=$1 digest
  digest=$(timeout 60s docker buildx imagetools inspect "$repository/$image:sha-${sha:0:7}" \
    --format '{{.Manifest.Digest}}') || return 1
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
  source="$repository/$image@$digest"
  echo ">> reuse $image from $sha: $source"
}

# Only Paseo has a complete, pinned build subtree. Never apply this fallback
# to resident evidence or to a PR's base. An unavailable history means build.
resolve_paseo_ancestor() {
  local successful history candidate current_tree prior_tree
  successful=$(timeout 30s gh api \
    "repos/$GITHUB_REPOSITORY/actions/workflows/ci.yml/runs?branch=main&event=push&status=success&per_page=10" \
    --jq '.workflow_runs[] | select(.event == "push" and .head_branch == "main" and .conclusion == "success") | .head_sha') || return 1
  [[ -n "$successful" ]] || return 1
  timeout 60s git fetch --no-tags --depth=11 origin "$GITHUB_SHA" || return 1
  history=$(git rev-list --first-parent --skip=1 --max-count=10 "$GITHUB_SHA") || return 1
  current_tree=$(git rev-parse --verify "$GITHUB_SHA:deploy/paseo") || return 1
  while read -r candidate; do
    [[ -n "$candidate" && "$candidate" != "$before" ]] || continue
    grep -Fxq "$candidate" <<< "$successful" || continue
    prior_tree=$(git rev-parse --verify "$candidate:deploy/paseo") || return 1
    [[ "$current_tree" == "$prior_tree" ]] || return 1
    resolve "$candidate"
    return $?
  done <<< "$history"
  return 1
}

while (( $# )); do
  image=$1
  changed=$2
  shift 2
  if [[ "$changed" != true && "$changed" != false ]]; then
    echo "Missing or invalid change flag for $image: $changed" >&2
    exit 1
  fi
  build=true
  source=''
  if [[ "$changed" == false && "$before" =~ ^[0-9a-f]{40}$ && "$before" != 0000000000000000000000000000000000000000 ]]; then
    if resolve "$before" || { [[ "$image" == paseo-central ]] && resolve_paseo_ancestor; }; then
      build=false
    else
      echo "::notice::Cannot resolve an eligible $image digest; building from checkout."
    fi
  fi
  suffix=''
  if [[ "$multiple" == true ]]; then suffix="-$image"; fi
  echo ">> build $image=$build"
  printf 'build%s=%s\nsource%s=%s\n' "$suffix" "$build" "$suffix" "$source" >> "$GITHUB_OUTPUT"
done
