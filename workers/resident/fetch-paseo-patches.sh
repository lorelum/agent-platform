#!/usr/bin/env bash
set -euo pipefail
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
target=${1:?usage: fetch-paseo-patches.sh NEW_CONTEXT_DIRECTORY}
if [[ -e "$target" ]]; then echo 'Patch context already exists' >&2; exit 1; fi
if ! read -r revision checksum extra < "$root/paseo-patch.lock"; then
  echo 'Pin the public Paseo patch commit and its archive digest in workers/resident/paseo-patch.lock' >&2
  exit 1
fi
if [[ ! "$revision" =~ ^[0-9a-f]{40}$ || ! "$checksum" =~ ^[0-9a-f]{64}$ || -n "$extra" ]]; then
  echo 'Invalid Paseo patch pin' >&2
  exit 1
fi
archive=$(mktemp)
trap 'rm -f -- "$archive"' EXIT
curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --max-time 120 \
  "https://codeload.github.com/OutsrYingq/paseo-worker-runtime/tar.gz/$revision" --output "$archive"
printf '%s  %s\n' "$checksum" "$archive" | sha256sum --check --status
mkdir -- "$target"
tar -xzf "$archive" --strip-components=1 -C "$target"
