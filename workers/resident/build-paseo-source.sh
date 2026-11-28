#!/usr/bin/env bash
set -euo pipefail

lock=$1
out=$2
read -r revision < "$lock"
if [[ ! "$revision" =~ ^[0-9a-f]{40}$ ]]; then
    echo 'Paseo source lock must contain a full Git commit SHA' >&2
    exit 1
fi
mkdir -p "$out"
cd "$out"
git init -q
git -c http.followRedirects=false fetch -q --no-tags --depth=1 https://github.com/OutsrYingq/paseo.git "$revision"
test "$(git rev-parse FETCH_HEAD)" = "$revision"
git -c core.autocrlf=false checkout -q --detach "$revision"
rm -rf .git

# npm prune follows the manifest workspace list even when passed -w filters.
# Keep the server/CLI dependency graph and the built-in plugins they load.
node --input-type=module <<'JS'
import { readFileSync, writeFileSync } from 'node:fs';
const manifest = JSON.parse(readFileSync('package.json', 'utf8'));
manifest.workspaces = [
  'plugins', 'packages/highlight', 'packages/plugin', 'packages/protocol',
  'packages/client', 'packages/server', 'packages/relay', 'packages/cli',
];
writeFileSync('package.json', JSON.stringify(manifest));
JS
rm -rf packages/app packages/desktop packages/website \
    packages/expo-two-way-audio packages/react-native-enriched-markdown
export ONNXRUNTIME_NODE_INSTALL=skip
npm ci --include-workspace-root --workspaces --ignore-scripts --no-audit --no-fund
npm rebuild node-pty
npm run build:server
npm prune --include-workspace-root --workspaces --omit=dev --ignore-scripts --no-audit --no-fund
# Both Claude binaries resolve as optional deps on linux/x64. The roles use
# glibc, and the SDK selects the musl package only on musl.
rm -rf node_modules/@anthropic-ai/claude-agent-sdk-linux-x64-musl
node --input-type=module -e 'import {startRemoteCentral, startResidentExecution} from "@getpaseo/server/remote-workers"; if (!startRemoteCentral || !startResidentExecution) process.exit(1)'
