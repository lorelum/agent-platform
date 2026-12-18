# Third-Party Notices

AgentPlatform itself is licensed under the [Apache License 2.0](LICENSE).

In addition to Go, npm, and Debian base-image dependencies (each governed by its own upstream license), AgentPlatform's container images actively bundle, extract, or redistribute the third-party components listed below. Exact pinned versions and digests are maintained in each Dockerfile, lockfile, and `deploy/paseo/source.env`.

## Paseo (`@getpaseo/server` and `OutsrYingq/paseo`)

- **License**: Apache License 2.0 (third-party components incorporated into Paseo remain under their respective licenses)
- **Copyright**: Copyright (c) 2025-present Mohamed Boudra
- **Upstream**: <https://www.npmjs.com/package/@getpaseo/server> · <https://github.com/OutsrYingq/paseo>
- **Usage & Modification Notice**:
  - `resident-worker` (`workers/resident/Dockerfile`) extracts the terminal worker, stock Codex hooks, and six native skill bundles from the pinned `@getpaseo/server` release tarball, and builds `paseo-background-work.mjs` from `packages/server/src/server/agent/providers/omp/background-work-extension.ts` at the commit pinned in `deploy/paseo/source.env`.
  - `paseo-central` is built and redistributed from the AgentPlatform-adapted Paseo fork (`OutsrYingq/paseo`, pinned in `deploy/paseo/source.env`), which modifies upstream Paseo to add AgentPlatform control-plane admission, mTLS worker-bridge routing, and AP conversation integration.
- **In-Image License**:
  - `resident-worker`: `/usr/share/doc/agent-platform/licenses/paseo/LICENSE` (extracted from the verified `@getpaseo/server` release tarball; covers both the extracted `@getpaseo/server` assets and `background-work-extension.ts` from `OutsrYingq/paseo`).
  - `paseo-central`: built directly from the pinned `OutsrYingq/paseo` source tree, which includes upstream `LICENSE`.

## OMP (`@oh-my-pi/pi-coding-agent`)

- **License**: MIT License
- **Upstream**: <https://www.npmjs.com/package/@oh-my-pi/pi-coding-agent>
- **Usage & Modification Notice**: Packaged in `omp-assets` (`agents/omp/resident/Dockerfile`). AgentPlatform applies build-time adapter scripts (`agents/omp/resident/adapt-mcp.mjs`, `agents/omp/resident/adapt-prompt.mjs`) to the installed package inside the image.
- **In-Image License**: `/opt/agent-assets/omp/node_modules/@oh-my-pi/pi-coding-agent/LICENSE` and `/opt/agent-assets/omp/node_modules/@oh-my-pi/pi-coding-agent/THIRD-PARTY-NOTICES.txt` in `omp-assets` (mounted at `/opt/agents/omp/node_modules/@oh-my-pi/pi-coding-agent/...` in the resident Worker).

## Bun (`oven/bun`)

- **License**: MIT License (Bun statically links JavaScriptCore / WebKit under LGPL-2.0 and other libraries documented in upstream `LICENSE.md`)
- **Upstream**: <https://github.com/oven-sh/bun> · <https://github.com/oven-sh/bun/blob/main/LICENSE.md>
- **Usage**: The `bun` binary is copied into `omp-assets` (`agents/omp/resident/Dockerfile`) as the runtime for OMP and its custom runner.
- **In-Image License**: `/opt/agent-assets/omp/licenses/bun/LICENSE` in `omp-assets` (mounted at `/opt/agents/omp/licenses/bun/LICENSE` in the resident Worker; verbatim copy of upstream `oven-sh/bun` tag `bun-v1.4.5` `LICENSE.md` bundled via `agents/omp/resident/licenses/bun/LICENSE`).

## OpenAI Codex CLI (`@openai/codex`)

- **License**: Apache License 2.0
- **Upstream**: <https://github.com/openai/codex> · <https://www.npmjs.com/package/@openai/codex>
- **Usage**: Packaged in `codex-assets` (`agents/codex/resident/Dockerfile`).
- **In-Image Package & Notices**: Installed under `/opt/agent-assets/codex/node_modules/@openai/codex` in `codex-assets` (exported to `/opt/agents/codex/node_modules/@openai/codex` in the resident Worker), preserving upstream `package.json` (`Apache-2.0` metadata) and bundled voice runtime notices under `node_modules/@openai/codex-linux-x64/vendor/x86_64-unknown-linux-musl/codex-resources/voice/NOTICE.md` and `voice/licenses/`. (The upstream `@openai/codex` npm tarball does not ship a standalone top-level `LICENSE` file.)

## Pi (`@earendil-works/pi-coding-agent`)

- **License**: MIT License
- **Upstream**: <https://www.npmjs.com/package/@earendil-works/pi-coding-agent>
- **Usage**: Packaged in `pi-runtime` (`agents/pi/execution/Dockerfile`).
- **In-Image Package**: Installed under `/rt/pi/node_modules/@earendil-works/pi-coding-agent` in `pi-runtime`, preserving upstream `package.json` (`MIT` metadata). (The upstream `@earendil-works/pi-coding-agent` npm tarball does not ship a standalone top-level `LICENSE` file.)

## GitHub CLI (`gh`)

- **License**: MIT License
- **Upstream**: <https://github.com/cli/cli>
- **Usage**: Packaged as a pinned Linux binary in `control-plane` (`deploy/platform/Dockerfile.control-plane`) and `resident-worker` (`workers/resident/Dockerfile`).
- **In-Image License**: `/usr/share/doc/agent-platform/licenses/gh/LICENSE` in both `control-plane` and `resident-worker` (extracted from the verified `gh` release tarball).

## Lark CLI (`lark-cli`)

- **License**: MIT License
- **Upstream**: <https://github.com/larksuite/cli>
- **Usage**: Packaged as a pinned Linux binary in `resident-worker` (`workers/resident/Dockerfile`).
- **In-Image License**: `/usr/share/doc/agent-platform/licenses/lark-cli/LICENSE` in `resident-worker` (extracted from the verified `lark-cli` release tarball).
