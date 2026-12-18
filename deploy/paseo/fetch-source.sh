#!/usr/bin/env bash
# Read, validate, and shallow-checkout the pinned Paseo source commit without auth headers.
set -euo pipefail

source_file=${1:-deploy/paseo/source.env}
checkout_dir=${2:-}

if [[ ! -f "$source_file" ]]; then
  echo "Missing Paseo source pin file: ${source_file}" >&2
  exit 1
fi

PASEO_REPO=
PASEO_COMMIT=
PASEO_NODE_IMAGE=
while IFS= read -r line || [[ -n "$line" ]]; do
  [[ -z "$line" || "$line" == \#* ]] && continue
  if [[ "$line" != *=* ]]; then
    echo "Invalid line in ${source_file}: ${line}" >&2
    exit 1
  fi
  key=${line%%=*}
  value=${line#*=}
  case "$key" in
    PASEO_REPO) PASEO_REPO=$value ;;
    PASEO_COMMIT) PASEO_COMMIT=$value ;;
    PASEO_NODE_IMAGE) PASEO_NODE_IMAGE=$value ;;
    *)
      echo "Unknown key in ${source_file}: ${key}" >&2
      exit 1
      ;;
  esac
done < "$source_file"

if [[ ! "$PASEO_REPO" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]]; then
  echo "Invalid PASEO_REPO in ${source_file}: ${PASEO_REPO}" >&2
  exit 1
fi
if [[ ! "$PASEO_COMMIT" =~ ^[0-9a-f]{40}$ ]]; then
  echo "PASEO_COMMIT must be a 40-character lowercase hex SHA: ${PASEO_COMMIT}" >&2
  exit 1
fi
if [[ ! "$PASEO_NODE_IMAGE" =~ ^[^[:space:]]+@sha256:[0-9a-f]{64}$ ]]; then
  echo "PASEO_NODE_IMAGE must be pinned by @sha256 digest: ${PASEO_NODE_IMAGE}" >&2
  exit 1
fi

if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
  printf 'repo=%s\ncommit=%s\nnode-image=%s\n' "$PASEO_REPO" "$PASEO_COMMIT" "$PASEO_NODE_IMAGE" >> "$GITHUB_OUTPUT"
fi

if [[ -n "$checkout_dir" ]]; then
  if [[ -e "$checkout_dir" ]]; then
    echo "Refusing to overwrite existing path: ${checkout_dir} (remove it first or choose a new target directory)" >&2
    exit 1
  fi
  git init -q "$checkout_dir"
  git -C "$checkout_dir" remote add origin "https://github.com/${PASEO_REPO}.git"
  git -C "$checkout_dir" fetch --no-tags --depth=1 origin "$PASEO_COMMIT"
  git -C "$checkout_dir" checkout -q --detach FETCH_HEAD
  actual=$(git -C "$checkout_dir" rev-parse HEAD)
  if [[ "$actual" != "$PASEO_COMMIT" ]]; then
    echo "Checked out Paseo commit ${actual}, expected ${PASEO_COMMIT}" >&2
    exit 1
  fi
  echo ">> Checked out ${PASEO_REPO}@${PASEO_COMMIT} into ${checkout_dir}"
fi
