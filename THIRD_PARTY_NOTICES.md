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

## OMP (`@oh-my-pi/pi-coding-agent`)

- **License**: MIT License
- **Upstream**: <https://www.npmjs.com/package/@oh-my-pi/pi-coding-agent>
- **Usage & Modification Notice**: Packaged in `omp-assets` (`agents/omp/resident/Dockerfile`). AgentPlatform applies build-time adapter scripts (`agents/omp/resident/adapt-mcp.mjs`, `agents/omp/resident/adapt-prompt.mjs`) to the installed package inside the image.

## Bun (`oven/bun`)

- **License**: MIT License (Bun statically links JavaScriptCore / WebKit under LGPL-2.0 and other libraries documented in upstream `LICENSE.md`)
- **Upstream**: <https://github.com/oven-sh/bun> · <https://github.com/oven-sh/bun/blob/main/LICENSE.md>
- **Usage**: The `bun` binary is copied into `omp-assets` (`agents/omp/resident/Dockerfile`) as the runtime for OMP and its custom runner.

## OpenAI Codex CLI (`@openai/codex`)

- **License**: Apache License 2.0
- **Upstream**: <https://github.com/openai/codex> · <https://www.npmjs.com/package/@openai/codex>
- **Usage**: Packaged in `codex-assets` (`agents/codex/resident/Dockerfile`).

## Pi (`@earendil-works/pi-coding-agent`)

- **License**: MIT License
- **Upstream**: <https://www.npmjs.com/package/@earendil-works/pi-coding-agent>
- **Usage**: Packaged in `pi-runtime` (`agents/pi/execution/Dockerfile`).

## GitHub CLI (`gh`)

- **License**: MIT License
- **Upstream**: <https://github.com/cli/cli>
- **Usage**: Packaged as a pinned Linux binary in `control-plane` (`deploy/platform/Dockerfile.control-plane`) and `resident-worker` (`workers/resident/Dockerfile`).

## Lark CLI (`lark-cli`)

- **License**: MIT License
- **Upstream**: <https://github.com/larksuite/cli>
- **Usage**: Packaged as a pinned Linux binary in `resident-worker` (`workers/resident/Dockerfile`).
