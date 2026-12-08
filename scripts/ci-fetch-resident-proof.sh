#!/usr/bin/env bash
# Fetch evidence only from this repository's successful main push CI attempt.
set -euo pipefail

commit=${1:?missing main source commit}
dir=${2:?missing fresh proof directory}
[[ "$commit" =~ ^[0-9a-f]{40}$ ]]
# GitHub uses the zero OID when a ref has no preceding commit.
if [[ "$commit" == 0000000000000000000000000000000000000000 ]]; then
  exit 0
fi

run=$(gh api "repos/${GITHUB_REPOSITORY}/actions/workflows/ci.yml/runs?branch=main&event=push&status=success&head_sha=${commit}&per_page=1" \
  --jq ".workflow_runs | if type != \"array\" then error(\"Missing workflow runs\") elif length == 0 then empty else .[0] | if .head_branch == \"main\" and .head_sha == \"$commit\" and .event == \"push\" and .conclusion == \"success\" then \"\(.id) \(.run_attempt)\" else error(\"Unexpected proof source run\") end end")
if [[ -z "$run" ]]; then
  exit 0
fi
read -r run_id attempt <<< "$run"
[[ "$run_id" =~ ^[1-9][0-9]*$ && "$attempt" =~ ^[1-9][0-9]*$ ]]
name="resident-proof-${attempt}"
retained_artifact() {
  gh api "repos/${GITHUB_REPOSITORY}/actions/runs/${run_id}/artifacts?name=${name}" \
    --jq ".artifacts | if type != \"array\" then error(\"Missing artifacts\") else
      [.[] | if .name != \"$name\" or (.expired | type) != \"boolean\" then
        error(\"Invalid proof artifact\") else select(.expired == false) end]
      | if length == 0 then empty elif length == 1 then .[0] | \"\(.id) \(.digest)\"
        else error(\"Ambiguous resident evidence artifact\") end end"
}
artifact=$(retained_artifact)
if [[ -z "$artifact" ]]; then
  exit 0
fi
read -r artifact_id digest <<< "$artifact"
[[ "$artifact_id" =~ ^[1-9][0-9]*$ && "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
archive="$dir/proof.zip"
if ! gh api "repos/${GITHUB_REPOSITORY}/actions/artifacts/${artifact_id}/zip" > "$archive"; then
  # Retention can expire between listing and download. Never use partial output.
  artifact=$(retained_artifact)
  [[ -z "$artifact" ]]
  exit 0
fi
if ! printf '%s  %s\n' "${digest#sha256:}" "$archive" | sha256sum --check --status; then
  echo 'Published resident proof archive failed its SHA-256 check' >&2
  exit 1
fi
python3 - "$archive" "$dir/resident-proof.json" <<'PY'
from pathlib import Path
import sys
from zipfile import ZipFile

with ZipFile(sys.argv[1]) as archive:
    name = "resident-proof.json"
    if archive.namelist() != [name]:
        raise ValueError("Unexpected published proof archive contents")
    Path(sys.argv[2]).write_bytes(archive.read(name))
PY
