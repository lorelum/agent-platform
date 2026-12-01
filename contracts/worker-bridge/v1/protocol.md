# Resident worker bridge v1

[#454](https://github.com/lorelum/agent-platform/issues/454) owns this private AP wire contract. The central Paseo adapter chooses an authorized Worker and workspace within the active Host. The Worker owns the native process and the three byte streams. See ADR 0029 for resident asset and trust boundaries.

## Connection and TLS

Use TLS 1.3 with client certificates and WebSocket over HTTP/1.1 `GET /v1/process`. Offer and require the selected WebSocket subprotocol `ap-worker-bridge.v1`. A missing or different selected subprotocol ends the connection before reading START or spawning a process. This subprotocol carries the major version. Revisions within v1 are limited to changes existing v1 readers accept. WebSocket compression is disabled.

The deployment issues the Worker a leaf with explicit `serverAuth`, a DNS/IP SAN for its TLS server name, and exactly one URI SAN `spiffe://agent-platform/worker-bridge/worker/<podUid>`. The Worker checks the URI, explicit purpose, validity and matching key at startup against its Pod UID supplied independently by the deployment. The central client validates the full chain against its configured Worker CA, validity, the expected DNS/IP SAN, explicit `serverAuth` and the exact single URI SAN with the expected UID. Use the assigned TLS server name even when dialing a separately resolved private address. Preserve TLS hostname verification when adding URI and purpose checks. An HTTP success or `STARTED` cannot substitute for peer authentication.

The central leaf has explicit `clientAuth` and exactly one URI SAN `spiffe://agent-platform/worker-bridge/central`. The Worker checks these after TLS verifies the chain, lifetime and usage against the configured central client CA. Use independent bridge credentials for these roles and restrict the listener to the private Worker network. The bridge only accepts an explicit private or loopback IP to bind. Both sides keep bridge credentials separate from the public Host password and AP operations IPC token. The child allowlist excludes those credentials and their path variables. The bridge and native programs share the same container and UID, so mounted files remain within a common trust domain.

## Messages and launch

A WebSocket **text message** contains one UTF-8 JSON control object with a `type`. A **binary message** contains one tag byte and 1–32,768 payload bytes. WebSocket fragmentation does not change either boundary. START text is limited to 32 KiB. Subsequent central control messages are at most 256 bytes. v1 permits the fields below. Payloads are opaque bytes, possibly split within a UTF-8 code point, JSON line or native chunk. Central retains the original Codex and OMP decoder sizes and semantics.

| Direction | Binary tag | Consumer |
| --- | --- | --- |
| Central → Worker | `01` | native stdin |
| Worker → Central | `02` | original adapter stdout decoder |
| Worker → Central | `03` | original adapter stderr consumer |

The first control must arrive within 5 seconds after upgrade and is `START`. The Worker accepts at most eight upgraded connections at once, including connections awaiting START and connections cleaning up. A full Worker returns HTTP 503 before upgrade. There is one launch per connection.

| START field | Consumer |
| --- | --- |
| `type: "START"` | First message and lifecycle dispatcher. |
| `podUid: string` | Compared with the Worker’s deployment UID before locating cwd or spawning. Central takes the UID from its selected target. |
| `cwd: string` | Central uses the registered Host workspace path. Worker resolves the absolute directory within `/workspace`, opens it within the root, and makes it the native OS cwd. |
| `launch` | `codex-app-server` runs `/opt/agents/codex/node_modules/.bin/codex app-server`. `omp-rpc-ui` runs `/opt/agents/omp/bin/omp --mode rpc-ui`. |
| `codex.goals?: boolean` | Optional Codex-only object. `prepareAppServerSpawn` maps true to `--enable goals`. |
| `omp.mode?: "full" \| "write" \| "ask"` | Optional OMP-only object. `resolveOmpLaunchMode` maps the values to `--approval-mode yolo`, `write`, `always-ask`. Default `full`. |
| `omp.model?`, `omp.thinking?` | Strings from `OmpStartSessionInput` for `--model` and `--thinking`. |
| `omp.smol?`, `omp.slow?`, `omp.plan?` | Strings from `OmpModelRoles` for `--smol`, `--slow`, `--plan`. |
| `omp.sessionFile?` | `OmpStartSessionInput.session` mapped to `--session`. Absolute Worker-native `.jsonl` file under the real `/var/lib/omp-state/sessions` or `custom-session-files` tree after resolving native links. Central uses a file already present on that Worker. |
| `omp.noSession?` | Boolean `OmpStartSessionInput.noSession`, mapped to `--no-session`; mutually exclusive with `sessionFile`. |
| `omp.appendSystemPrompt?` | String `OmpStartSessionInput.systemPrompt`, passed as one literal `--append-system-prompt=<value>` argument, including a leading `-`. |

`appendSystemPrompt` counts toward the independent 32 KiB JSON START budget. Paseo profiles can exceed that budget. Central must report a launch-size error without truncating the prompt. Supporting longer prompts requires agreement on capacity or a separate delivery mechanism before production rollout.

Omit empty optional strings. Model and thinking values must not start with `-`. All OMP string values exclude NUL. OMP loads the matching fork's generated `paseo-background-work.mjs` from the fixed, deployment-owned read-only asset path `/opt/paseo-worker-assets/paseo-background-work.mjs`. Missing extension rejects OMP launch. Worker environment starts from a fixed executable/tool PATH and an explicit allowlist in `launch_linux.go` for Worker-assigned HOME/XDG/native profiles, model configuration values, proxies, CA paths and managed-tool settings. AP's native config files and CLI wrappers retain their paths. START contains neither command prefixes, generic CLI options, env overlays, shell commands, nor wrapper/plugin definitions. Codex’s `initialize`/`initialized`, model, thread options and resume identifiers travel via native RPC. Central also owns OMP readiness, protocol negotiation and any native format conversion for resume. Native approval, compaction and turn completion use the original adapter events.

`START_FAILED` contains `error` (`invalid_start`, `target_mismatch`, `invalid_workspace`, `invalid_launch`, `spawn_failed`) and is terminal. An unreadable or oversized START can instead close the connection directly. `STARTED` confirms OS spawn of the bubblewrap monitor and contains `bytes: 32768`, the initial stdin credit window. The monitor can still fail to set up the namespace or exec the native program. Its diagnostic goes to stderr and its exit is reported through `FINISHED`. Native readiness comes from the native RPC.

## Streams and termination

Each launch uses bubblewrap with its own user and PID namespaces, a fresh `/proc`, the existing Worker mounts, and the existing network namespace. The namespace PID 1 reaps orphaned descendants. The candidate keeps system bubblewrap at a private path for the bridge so Codex uses its bundled sandbox helper. That helper lets Codex recognize a denied second procfs mount and retry without that mount, retaining command sandboxing and PID isolation. The candidate needs the existing resident sandbox permissions (Unconfined seccomp and AppArmor, `procMount: Unmasked`, `hostUsers: false` in Kubernetes). For isolated Docker tests use `--security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined`. A bridge namespace setup failure prevents native execution.

* Central sends at most **one** stdin binary message in flight, up to the initial window. It must wait for `STDIN_CREDIT { bytes }` for that block before sending another. `bytes` is the exact previous payload size. Credit means all those bytes were written into the OS stdin pipe. It replenishes the entire single-message window and says nothing about native consumption. Central also bounds its own write queue and stops submitting on backpressure. A native stdin close may leave the last block uncredited while output and exit continue.
* Central can send `STDIN_EOF` before the prior block is credited. It is ordered behind that block and half-closes that OS pipe. Central may send `TERMINATE` at any time after `STARTED`, including while awaiting credit or after stdin EOF. No subsequent stdin or EOF is permitted. There is room for one data block and ordered EOF, so the Worker reader can reach TERMINATE while its independent pipe writer is blocked. Protocol violations close the connection and stop its process.
* stdout and stderr each have one reusable chunk. When both are ready they rotate, with each channel preserving byte order and its own EOF (`STDOUT_EOF` or `STDERR_EOF`). The two EOFs may appear in either order and can precede process exit. There is no total order across the native streams. Each application write has a 2-second deadline. The Worker sends WebSocket ping every 10 seconds with a 5-second pong deadline. Central continues servicing WebSocket control frames even when waiting for credit. Failure of the TCP/WebSocket, heartbeat or outbound send leads to the same cleanup as connection cancellation.
* `TERMINATE` and connection loss close stdin and give the monitor up to 500 ms to report native exit. Natural monitor exit needs no grace period. The bridge then signals the monitor's process group with SIGKILL to reach bubblewrap's namespace PID 1. Linux kills and reaps that namespace's descendants, including programs that called `setsid()`. The bridge waits up to 2 seconds for the monitor and adopted namespace init to exit and be reaped. If that fails it exits so the candidate container runtime can clean up. Retained stdout/stderr bytes and both EOFs may drain for up to 5 seconds after reap.
* `FINISHED` is terminal and follows both EOFs and successful namespace reap. It has `reason: "exit"` when the bridge observed monitor exit first or `reason: "terminated"` when it processed TERMINATE first. Exactly one of `exitCode` (including zero) or `signal` (positive Linux signal number) describes the actual OS wait status of the bubblewrap monitor. Bubblewrap can encode a native signal as an ordinary exit code. Central treats every `exitCode` literally. A drain cutoff or disconnect before `FINISHED` means interruption or unknown result. Either terminal JSON response can be followed by transport EOF without a WebSocket close handshake. Central can open a new connection and use native session recovery.

Implementation uses `github.com/coder/websocket v1.8.15`, pinned in root `go.mod` and `go.sum`. `testdata/vectors.json` is directly consumable by a TypeScript adapter. The binary payloads are hex encoded for the fixtures only.

## Reproduce the standard OMP launch

Use the standard OMP 19.1.1 and Bun 1.4.4 assets from `agents/omp/resident/Dockerfile`. Run the asset image with `/opt/agents/omp` as its argument and a volume mounted at that path. Mount the populated volume at the same path in the candidate.

Generate the extension from [Paseo v0.18.2 at `7762ce06398a365a31befd507da9319d0175b6b6`](https://github.com/OutsrYingq/paseo/tree/7762ce06398a365a31befd507da9319d0175b6b6). With the checkout's dependencies installed, run from its root:

```sh
asset_dir=$(mktemp -d)
bun -e '
  import { copyFile } from "node:fs/promises";
  import { createOmpBackgroundWorkExtensionFile } from "./packages/server/src/server/agent/providers/omp/background-work-extension.ts";
  const extension = await createOmpBackgroundWorkExtensionFile();
  try { await copyFile(extension.path, process.argv[1]); }
  finally { await extension.cleanup(); }
' "$asset_dir/paseo-background-work.mjs"
chmod 0444 "$asset_dir/paseo-background-work.mjs"
```

The verified extension has SHA-256 `49084960a54de6bd4f49231b0c724392020949f0ee620f18076bcf27c293c0b7`. Bind-mount it read-only at `/opt/paseo-worker-assets/paseo-background-work.mjs` in the candidate. With the test mTLS identities and a real Worker `/workspace`, send `START` for `omp-rpc-ui` with the candidate's `podUid` and `omp: {"noSession":true}`. Reassemble native stdout (`0x02` frames) as newline-delimited JSON and require an OMP `{"type":"ready",...}` event. Send `TERMINATE` and check both stream EOFs followed by `FINISHED`. `STARTED` alone verifies only the bridge monitor spawn.
