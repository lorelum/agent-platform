# Resident worker bridge v2

[#454](https://github.com/lorelum/agent-platform/issues/454) owns this private AP wire contract. The central Paseo adapter chooses an authorized Worker and workspace within the active Host. The Worker owns the native process and the three byte streams. See [ADR 0029](../../../docs/adr/0029-multi-agent-resident-environment.md) for resident asset and trust boundaries. Related endpoints on the same Worker Bridge process: [workspace protocol v1](../workspace-read/v1/protocol.md) (`:4601 /v1/workspace/*`), [Agent Run v1](../../agent-run/v1/protocol.md), and terminal `:4602` ([paseo-admission.yaml](../../http/paseo-admission.yaml) / [worker-codex-terminal-activity.yaml](../../http/worker-codex-terminal-activity.yaml)).

## Connection and TLS

Use TLS 1.3 with client certificates and WebSocket over HTTP/1.1 `GET /v1/process`. Offer and require the selected WebSocket subprotocol `ap-worker-bridge.v2`. The subprotocol carries the wire major version independently of the endpoint path. The Worker rejects an offer missing v2 with HTTP 400 before upgrading. Central must validate the selection before sending a control message. WebSocket compression is disabled.

The deployment issues the Worker a leaf with explicit `serverAuth`, a DNS/IP SAN for its TLS server name, and exactly one URI SAN `spiffe://agent-platform/worker-bridge/worker/<podUid>`. The Worker checks the URI, explicit purpose, validity and matching key at startup against its Pod UID supplied independently by the deployment. The central client validates the full chain against its configured Worker CA, validity, the expected DNS/IP SAN, explicit `serverAuth` and the exact single URI SAN with the expected UID. Use the assigned TLS server name even when dialing a separately resolved private address. Preserve TLS hostname verification when adding URI and purpose checks. An HTTP success or `STARTED` cannot substitute for peer authentication.

The central leaf has explicit `clientAuth` and exactly one URI SAN `spiffe://agent-platform/worker-bridge/central`. The Worker checks these after TLS verifies the chain, lifetime and usage against the configured central client CA. Use independent bridge credentials for these roles and restrict the listener to the private Worker network. The bridge only accepts an explicit private or loopback IP to bind. Both sides keep bridge credentials separate from the public Host password and AP operations IPC token. The child allowlist excludes those credentials and their path variables. The bridge and native programs share the same container and UID, so mounted files remain within a common trust domain.

## Messages and launch

A WebSocket **text message** contains one UTF-8 JSON control object with a `type`. A **binary message** contains one tag byte and 1–32,768 payload bytes. WebSocket fragmentation does not change either boundary. START text is limited to 32 KiB. Other central control messages are at most 256 bytes. Payloads are opaque bytes, possibly split within a UTF-8 code point, JSON line or native chunk. Central retains the original Codex and OMP decoder sizes and semantics.

| Direction | Binary tag | Consumer |
| --- | --- | --- |
| Central → Worker | `01` | native stdin |
| Worker → Central | `02` | original adapter stdout decoder |
| Worker → Central | `03` | original adapter stderr consumer |

Central sends `{"type":"PREPARE_START","podUid":"…","launch":"…","writerKey":"…"}` within 5 seconds of upgrade. `launch` uses one of the START launch kinds. `writerKey` is 1–64 ASCII letters, digits, underscores, or hyphens. Its scope is the authenticated Pod UID and launch kind. Central uses the registered agent UUID for each agent's process on both initial launch and resume, including a mode change that restarts the process. An auxiliary launch without a durable writer can use a key scoped to its own operation.

The Worker acquires the reservation and sends `{"type":"START_PREPARED"}`. Central waits for this response before sending START on the same socket. START must arrive within 5 seconds of the response, and its Pod UID and launch kind must match the reservation. A connection can launch at most one process. The Worker accepts at most eight upgraded connections, including connections awaiting launch and cleaning up. A full Worker returns HTTP 503 before upgrade.

An existing reservation yields a terminal `START_FAILED` with `error: "writer_busy"`. It can represent a socket awaiting START, a live process, or a process awaiting reap. On loss or expiry before START, the Worker drops the reservation when that socket can no longer launch. Once spawning succeeds, the reservation lasts until successful reap, including when the active socket disconnects or its `STARTED` response is lost. Reap failure retains the reservation until the resident container stops. The resident supervisor ties bridge uptime to container uptime, so in-memory reservations are scoped to the running container.

For an interrupted launch, `START_PREPARED` on a new connection for the same key establishes that the prior connection has either lost its right to launch or its process was reaped. This also applies after Central restarts if it reuses the registered agent's key. A reservation for a different Pod, launch kind, or key gives no information about the prior process.

| START field | Consumer |
| --- | --- |
| `type: "START"` | Launch dispatcher after `START_PREPARED`. |
| `podUid: string` | Compared with the Worker’s deployment UID before locating cwd or spawning. Central takes the UID from its selected target. |
| `cwd: string` | Central uses the registered Host workspace path. Worker resolves the absolute directory within `/workspace`, opens it within the root, and makes it the native OS cwd. |
| `launch` | `codex-app-server` runs `/opt/agents/codex/node_modules/.bin/codex app-server`. `omp-rpc-ui` runs `/opt/agents/omp/bin/omp --mode rpc-ui`. |
| `codex.goals?: boolean` | Optional Codex-only object. `prepareAppServerSpawn` maps true to `--enable goals`. |
| `omp.mode?: "full" \| "write" \| "ask"` | Optional OMP-only object. `resolveOmpLaunchMode` maps the values to `--approval-mode yolo`, `write`, `always-ask`. Default `full`. |
| `omp.model?`, `omp.thinking?` | Strings from `OmpStartSessionInput` for `--model` and `--thinking`. |
| `omp.smol?`, `omp.slow?`, `omp.plan?` | Strings from `OmpModelRoles` for `--smol`, `--slow`, `--plan`. |
| `omp.sessionFile?` | `OmpStartSessionInput.session` mapped to `--session`. Absolute Worker-native `.jsonl` file under the real `/var/lib/omp-state/sessions` or `custom-session-files` tree after resolving native links. Central uses a file already present on that Worker. |
| `omp.noSession?` | Boolean `OmpStartSessionInput.noSession`, mapped to `--no-session`; mutually exclusive with `sessionFile`. |
| `omp.noSkills?` | Boolean `OmpStartSessionInput.noSkills`, mapped to `--no-skills` so lightweight catalog probes skip Worker skill loading and startup routing-hint compression. |
| `omp.noTitle?` | Boolean `OmpStartSessionInput.noTitle`, mapped to `--no-title`. |
| `omp.appendSystemPrompt?` | String `OmpStartSessionInput.systemPrompt`, passed as one literal `--append-system-prompt=<value>` argument, including a leading `-`. |

`appendSystemPrompt` counts toward the independent 32 KiB JSON START budget. Paseo profiles can exceed that budget. Central must report a launch-size error without truncating the prompt. Supporting longer prompts requires agreement on capacity or a separate delivery mechanism before production rollout.

Omit empty optional strings. Model and thinking values must not start with `-`. All OMP string values exclude NUL. OMP loads the matching fork's generated `paseo-background-work.mjs` from the fixed, deployment-owned read-only asset path `/opt/paseo-worker-assets/paseo-background-work.mjs`. Missing extension rejects OMP launch. Worker environment starts from a fixed executable/tool PATH and an explicit allowlist in `launch_linux.go` for Worker-assigned HOME/XDG/native profiles, model configuration values, proxies, CA paths and managed-tool settings. AP's native config files and CLI wrappers retain their paths. START contains neither command prefixes, generic CLI options, env overlays, shell commands, nor wrapper/plugin definitions. Codex’s `initialize`/`initialized`, model, thread options and resume identifiers travel via native RPC. Central also owns OMP readiness, protocol negotiation and any native format conversion for resume. Native approval, compaction and turn completion use the original adapter events.

`START_FAILED` is terminal. All defined codes (`invalid_start`, `target_mismatch`, `invalid_workspace`, `invalid_launch`, `spawn_failed`, `writer_busy`) mean this connection spawned no process. `writer_busy` additionally means another connection still owns the reservation. Because `START` rejects unknown JSON fields before spawning, an older Worker that does not recognize `omp.noSkills` or `omp.noTitle` returns `START_FAILED` with `error: "invalid_start"`; a newer Central (still authenticated as role `central` against the target Pod UID) retries catalog discovery once without those optional flags and latches the fallback for that Pod generation. An unreadable or oversized control can instead close the connection directly. `STARTED` confirms OS spawn of the bubblewrap monitor and contains `bytes: 32768`, the initial stdin credit window. The monitor can still fail to set up the namespace or exec the native program. Its diagnostic goes to stderr and its exit is reported through `FINISHED`. Native readiness comes from the native RPC.


## Native Desktop skill files

Use the same Pod-bound mTLS target on 4601. `HEAD /v1/skills?podUid=<uid>` returns `204` with `X-AP-Worker-Pod-UID: <uid>` and `X-AP-Worker-Skills-Version: 1` when the expected native discovery link, mounted content volume and bundled catalog are present. Gate this probe on the pinned combination and Central's separate `AP-Paseo-Worker-Skills: 1` offer. Report `workerSkillsVersion: "1"` in admission only after exact runtime version and UID evidence. Failure leaves normal socket admission available. This version covers skill files. The CLI has its own availability and authorization.

`POST /v1/skills` accepts `application/json` with a 5-second request deadline. The request and success response each have a 32 KiB limit. Each request requires `podUid`, `op` and `selection`. Stale UIDs return `409` before filesystem access; unsupported methods return `405`, oversized bodies `413`, non-JSON content types `415`, and unavailable/shutting-down workers `503`. Selection is `{"mode":"all"}` or `{"mode":"custom","skills":[...]}`. Only `save` additionally takes `previousSelection` and `confirmedRemovals`. Names select catalog entries and never become filesystem paths.

| Operation | Effect |
| --- | --- |
| `status` | Read the current installed catalog entries and differences from the requested selection. |
| `reconcile` | Install or update selected entries. Leave pending deletions in `ops`. |
| `uninstall` | Remove the bridge's unmodified installs. Report against the requested selection. |
| `save` | Apply the requested selection. If any planned deletion lacks confirmation, make no changes and report against the previous selection with the removal list. |

Success returns `{podUid,status:{state,ops,available,installed}}`. States are `not-installed`, `up-to-date`, and `drift`. Each operation is `{kind:"add"|"update"|"delete",name}`. All arrays are sorted by name. `save` always adds `confirmationRequired`, either `null` or `{removals:[...]}`. A protected path blocks the mutation with `422`.

The Resident image extracts the unchanged Desktop bundles from integrity-checked `@getpaseo/server@0.18.2`. The bridge publishes real directories on the existing `/var/lib/worker-content/skills` mount, discovered through `/root/.agents/skills`. An ownership record and content digest identify unmodified bridge installs. Unowned paths and edited installs are protected. Directory descriptors, no-symlink lookup and no-replace publication confine file operations and prevent overwriting an intervening install. The bridge serializes its own operations. AP provisioning and native tools share the existing container UID and can change the volume independently.

Paseo Central persists the selection after a converged `save`. A filesystem failure or lost response can leave some file changes applied. Read status before retrying. Reconcile repairs selected entries without removing newly unselected ones. If an interruption or a concurrent replacement prevents safe restoration, a detached directory may be retained under `.paseo-skill-*` on the content volume, outside native discovery.

## Streams and termination

Each launch uses bubblewrap with its own user and PID namespaces, a fresh `/proc`, the existing Worker mounts (with `--tmpfs` masking over `/etc/worker-bridge`, `/etc/ipc`, `/root/.paseo`, and `/run/ap-worker-terminal`), and the existing network namespace. The namespace PID 1 reaps orphaned descendants. The candidate keeps system bubblewrap at a private path for the bridge so Codex uses its bundled sandbox helper. That helper lets Codex recognize a denied second procfs mount and retry without that mount, retaining command sandboxing and PID isolation. The candidate needs the existing resident sandbox permissions (Unconfined seccomp and AppArmor, `procMount: Unmasked`, `hostUsers: false` in Kubernetes). For isolated Docker tests use `--security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined`. A bridge namespace setup failure prevents native execution.

* Central sends at most **one** stdin binary message in flight, up to the initial window. It must wait for `STDIN_CREDIT { bytes }` for that block before sending another. `bytes` is the exact previous payload size. Credit means all those bytes were written into the OS stdin pipe. It replenishes the entire single-message window and says nothing about native consumption. Central also bounds its own write queue and stops submitting on backpressure. A native stdin close may leave the last block uncredited while output and exit continue.
* Central can send `STDIN_EOF` before the prior block is credited. It is ordered behind that block and half-closes that OS pipe. Central may send `TERMINATE` at any time after `STARTED`, including while awaiting credit or after stdin EOF. No subsequent stdin or EOF is permitted. There is room for one data block and ordered EOF, so the Worker reader can reach TERMINATE while its independent pipe writer is blocked. Protocol violations close the connection and stop its process.
* stdout and stderr each have one reusable chunk. When both are ready they rotate, with each channel preserving byte order and its own EOF (`STDOUT_EOF` or `STDERR_EOF`). The two EOFs may appear in either order and can precede process exit. There is no total order across the native streams. Each application write has a 2-second deadline. The Worker sends WebSocket ping every 10 seconds with a 5-second pong deadline. Central continues servicing WebSocket control frames even when waiting for credit. Failure of the TCP/WebSocket, heartbeat or outbound send leads to the same cleanup as connection cancellation.
* `TERMINATE` and connection loss close stdin and give the monitor up to 500 ms to report native exit. Natural monitor exit needs no grace period. The bridge then signals the monitor's process group with SIGKILL to reach bubblewrap's namespace PID 1. Linux kills and reaps that namespace's descendants, including programs that called `setsid()`. The bridge waits up to 2 seconds for the monitor and adopted namespace init to exit and be reaped. If that fails it exits so the candidate container runtime can clean up. Retained stdout/stderr bytes and both EOFs may drain for up to 5 seconds after reap.
* `FINISHED` is terminal and follows both EOFs and successful namespace reap. It has `reason: "exit"` when the bridge observed monitor exit first or `reason: "terminated"` when it processed TERMINATE first. Exactly one of `exitCode` (including zero) or `signal` (positive Linux signal number) describes the actual OS wait status of the bubblewrap monitor. Bubblewrap can encode a native signal as an ordinary exit code. Central treats every `exitCode` literally. A drain cutoff or disconnect before `FINISHED` means interruption or unknown result. Terminal responses can be followed by transport EOF without a WebSocket close handshake. Central opens a new connection and uses the same writer key when recovering the native session.

Implementation uses `github.com/coder/websocket v1.8.15`, pinned in root `go.mod` and `go.sum`. `testdata/vectors.json` is directly consumable by a TypeScript adapter. The binary payloads are hex encoded for the fixtures only.

## Reproduce the standard OMP launch

The `resident-worker` build generates the matching extension from [Paseo v0.22.2 at `f2dac8ad69836204076431a8b458d92d45328a08`](https://github.com/OutsrYingq/paseo/tree/f2dac8ad69836204076431a8b458d92d45328a08) (`packages/server/src/server/agent/providers/omp/integration-extension.ts`), verifies its SHA-256, and installs it read-only at `/opt/paseo-worker-assets/paseo-background-work.mjs`.

```sh
bash workers/resident/test/bridge-image-smoke.sh IMAGE CODEX_ASSETS_IMAGE OMP_ASSETS_IMAGE
```

The smoke reassembles native stdout until OMP reports `ready`. It verifies process completion separately from `STARTED`.
