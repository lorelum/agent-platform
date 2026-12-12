// Image smoke (issue #242): the built runtime image, injected into a Node 22 / glibc task image
// the way the Pod will do it (init copy -> read-only mount), run with the execution security
// context (non-root, drop ALL, no-new-privileges, read-only rootfs) against a mock model.
//
//   docker build -t ap-pi-runtime:dev . && RUNTIME_IMAGE=ap-pi-runtime:dev node test/image-smoke.mjs
//
// Needs docker only; nothing is pushed anywhere. Prints a JSON summary (sizes, copy timings).

import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const RUNTIME = process.env.RUNTIME_IMAGE || "ap-pi-runtime:dev";
// Pinned like the Dockerfile base images: a moving tag must not break CI.
const TASK_BASE = process.env.TASK_BASE_IMAGE || "node:22.23.3-bookworm-slim@sha256:c3de60bf2f9dd0ac6370e6117950ff62d6e339527e7472301c9c78a017978392";
const MUSL = process.env.MUSL_IMAGE || "mirror.gcr.io/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc";
const here = path.dirname(fileURLToPath(import.meta.url));
const lock = JSON.parse(readFileSync(path.join(here, "../package-lock.json"), "utf8"));
const expectedPiVersion = lock.packages["node_modules/@earendil-works/pi-coding-agent"].version;
const id = `${process.pid}-${Date.now().toString(36)}`;
const n = (s) => `apsmoke-${id}-${s}`;
const UID = "10001:10001";
const CARD = "PRACTICE-CARD-7f3a91";
const TOKEN = "tok-exec-smoke-0123456789";

// Everything created here carries label apsmoke=<run> so CI can sweep this run's leftovers if the
// runner is killed, without touching other runs on a shared Docker host.
const L = ["--label", `apsmoke=${process.env.APSMOKE_RUN || id}`];
const label = (a) => (a[0] === "run" ? ["run", ...L, ...a.slice(1)] : ["volume", "network"].includes(a[0]) && a[1] === "create" ? [a[0], "create", ...L, ...a.slice(2)] : a);
const docker = (args, opts = {}) => execFileSync("docker", label(args), { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], ...opts });
const dockerTry = (args, opts = {}) => spawnSync("docker", label(args), { encoding: "utf8", ...opts });
const vols = ["rt", "workspace", "session", "logs", "scratch", "scratch2", "logs2", "inputs"].map(n);
const [rt, workspace, session, logs, scratch, scratch2, logs2, inputs] = vols;
const net = n("net");
const taskImage = n("task");
const mockName = n("mock");

// Run a helper command in the runtime image (busybox) with a volume mounted at /v.
const vol = (v, script, ro = true) =>
  docker(["run", "--rm", "-u", "0", "-v", `${v}:/v${ro ? ":ro" : ""}`, "--entrypoint", "sh", RUNTIME, "-c", script]);

const secCtx = ["--read-only", "--user", UID, "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--tmpfs", "/tmp"];

function task(logVol, scratchVol, wrapperArgs, env = {}) {
  const e = Object.entries({
    PATH: "/rt/bin:/usr/local/bin:/usr/bin:/bin",
    AP_GATEWAY_BASE_URL: `http://${mockName}:18080/v1`,
    AP_GATEWAY_API: "openai-completions",
    AP_MODEL_ID: "mock-model",
    AP_EXEC_TOKEN: TOKEN,
    AP_DEP_MAP: JSON.stringify([{ from: "/opt/deps/app/node_modules", to: "app/node_modules" }]),
    ...env,
  }).flatMap(([k, v]) => ["-e", `${k}=${v}`]);
  return dockerTry([
    "run", "--rm", "--network", net, ...secCtx, "--entrypoint", "/rt/bin/ap-run", "-w", "/workspace",
    "-v", `${rt}:/rt:ro`, "-v", `${workspace}:/workspace`, "-v", `${session}:/session`,
    "-v", `${logVol}:/logs`, "-v", `${scratchVol}:/scratch`, "-v", `${inputs}:/inputs:ro`,
    ...e, taskImage, ...wrapperArgs,
  ]);
}

const summary = {};
function cleanup() {
  dockerTry(["rm", "-f", mockName]);
  dockerTry(["network", "rm", net]);
  dockerTry(["volume", "rm", "-f", ...vols]);
  dockerTry(["rmi", "-f", taskImage]);
}

try {
  // 1. task image stand-in: Node 22 / glibc with a read-only pre-installed dependency tree.
  const emptyCtx = mkdtempSync(path.join(os.tmpdir(), "apsmoke-ctx-"));
  docker(["build", "-q", "-t", taskImage, "-f", "-", emptyCtx], {
    stdio: ["pipe", "pipe", "pipe"],
    input: `FROM ${TASK_BASE}
RUN mkdir -p /opt/deps/app/node_modules/foo /opt/deps/app/node_modules/.bin \\
 && echo 'module.exports = 1' > /opt/deps/app/node_modules/foo/index.js \\
 && ln -s ../foo/index.js /opt/deps/app/node_modules/.bin/foo \\
 && chmod -R a-w /opt/deps
# docker copy-up gives an empty named volume the image dir's ownership; k8s emptyDir has no such step
RUN mkdir -p /workspace /session /logs /scratch && chown 10001:10001 /workspace /session /logs /scratch
`,
  });
  docker(["network", "create", net]);
  for (const v of vols) docker(["volume", "create", v]);
  const initMounts = vols.map((_, i) => `/vol${i}`);
  docker(["run", "--rm", "-u", "0", ...vols.flatMap((v, i) => ["-v", `${v}:${initMounts[i]}`]),
    "--entrypoint", "chown", RUNTIME, UID, ...initMounts]);

  // 2. mock model endpoint (separate container; never a real model).
  const commands = [
    'printf "%s\\n" "$HOME" "$PI_CODING_AGENT_DIR" "$TMPDIR" > "$TMPDIR/env.txt"; echo h > "$HOME/h.txt"; echo t > /tmp/t.txt; echo b > app/node_modules/.cache-probe; (touch /rootfs-probe 2>/dev/null && echo WRITABLE || echo READONLY) > rootfs.txt; id -u > uid.txt; grep CapEff /proc/self/status > cap.txt; echo first > one.txt',
    "echo second > two.txt",
  ];
  docker(["run", "-d", "--name", mockName, "--network", net, "-e", `MOCK_COMMANDS=${JSON.stringify(commands)}`, "-v", `${here}:/mock:ro`, TASK_BASE, "node", "/mock/mock-model.mjs"]);
  for (let i = 0; ; i++) {
    if (docker(["logs", mockName]).includes("mock listening")) break;
    assert.ok(i < 50, "mock did not start");
    await new Promise((r) => setTimeout(r, 200));
  }

  // 3. init container: copy /rt into the shared volume (non-root, read-only rootfs, drop ALL).
  const t0 = Date.now();
  docker(["run", "--rm", ...secCtx, "-v", `${rt}:/rt-out`, RUNTIME]);
  summary.initCopyWallMs = Date.now() - t0;
  summary.rtFiles = Number(vol(rt, "find /v | wc -l").trim());
  summary.rtMiB = Number(vol(rt, "du -sm /v | cut -f1").trim());
  summary.imageBytes = Number(docker(["image", "inspect", RUNTIME, "--format", "{{.Size}}"]).trim());

  // 4. injection probe in the task image under the execution security context.
  const probe = dockerTry(["run", "--rm", ...secCtx, "-v", `${rt}:/rt:ro`, "-e", "PATH=/rt/bin:/usr/local/bin:/usr/bin:/bin", "--entrypoint", "sh", taskImage, "-c",
    'node --version; pi --version; bash -c true && echo bash-ok; id -u; (touch /x 2>/dev/null && echo rootfs-writable || echo rootfs-readonly); grep CapEff /proc/self/status'], {});
  assert.equal(probe.status, 0, probe.stderr);
  const [nodeV, piV, bashOk, uid, rootfs, cap] = probe.stdout.trim().split("\n");
  assert.match(nodeV, /^v24\./);
  assert.equal(piV.trim(), expectedPiVersion);
  assert.equal(bashOk, "bash-ok");
  assert.notEqual(uid, "0");
  assert.equal(rootfs, "rootfs-readonly");
  assert.match(cap, /0000000000000000$/);

  // 5. inputs (the `inputs` init container's job; here written directly).
  vol(inputs, `printf 'FIRST-PROMPT-MARKER\\n' > /v/p1.md; printf 'SECOND-PROMPT-MARKER\\n' > /v/p2.md; printf '${CARD}\\n' > /v/card.md`, false);

  // 6. first execution.
  let r = task(logs, scratch, ["--prompt-file", "/inputs/p1.md", "--append-system-prompt", "/inputs/card.md"]);
  assert.equal(r.status, 0, `run1: ${r.stderr}`);
  assert.deepEqual(JSON.parse(vol(logs, "cat /v/wrapper-exit.json")), { source: "wrapper", phase: "pi", exitCode: 0, signal: null });
  const events = vol(logs, "cat /v/pi.stdout.jsonl");
  assert.ok(events.includes('"tool_execution_end"') && events.includes('"toolName":"bash"'), "no tool call in event stream");
  assert.ok(events.includes(CARD), "card expected in event stream");
  const sessionFile = vol(session, "find /v -name '*.jsonl'").trim().split("\n");
  assert.equal(sessionFile.length, 1);
  const firstHistory = vol(session, `cat ${sessionFile[0]}`);
  assert.ok(firstHistory.includes(CARD), "card expected in session");
  const sid = JSON.parse(firstHistory.split("\n", 1)[0]).id;

  // 7. artifact hygiene: runtime card absent from workspace; scratch-only writes absent from candidate dirs.
  assert.equal(vol(workspace, `grep -rl '${CARD}' /v || true`).trim(), "");
  const ws = vol(workspace, "cd /v && ls -A").trim().split("\n").sort();
  assert.deepEqual(ws, ["app", "cap.txt", "one.txt", "rootfs.txt", "uid.txt"]);
  assert.equal(vol(workspace, "cat /v/rootfs.txt").trim(), "READONLY");
  assert.notEqual(vol(workspace, "cat /v/uid.txt").trim(), "0");
  assert.match(vol(workspace, "cat /v/cap.txt"), /0000000000000000/);
  for (const v of [workspace, session, logs]) {
    assert.equal(vol(v, "find /v \\( -name h.txt -o -name t.txt -o -name env.txt -o -name models.json \\) | wc -l").trim(), "0", `scratch-only file leaked into ${v}`);
  }
  const [home, agentDir, tmp] = vol(scratch, "cat /v/tmp/env.txt").trim().split("\n");
  assert.deepEqual([home, agentDir, tmp], ["/scratch/home", "/scratch/pi-agent", "/scratch/tmp"]);
  // dependency tree: a real writable copy, in-tree link preserved
  assert.equal(vol(workspace, "[ -f /v/app/node_modules/foo/index.js ] && [ ! -L /v/app/node_modules ] && [ -f /v/app/node_modules/.cache-probe ] && echo ok").trim(), "ok");
  assert.equal(vol(workspace, "readlink /v/app/node_modules/.bin/foo").trim(), "../foo/index.js");
  assert.equal(vol(workspace, `grep -rl '${TOKEN}' /v || true`).trim(), "");

  // 8. second execution in a "different Pod" (fresh scratch + logs), resuming the session.
  r = task(logs2, scratch2, ["--prompt-file", "/inputs/p2.md", "--session", sid], { AP_DEP_MAP: "" });
  assert.equal(r.status, 0, `run2: ${r.stderr}`);
  assert.equal(vol(session, "find /v -name '*.jsonl' | wc -l").trim(), "1");
  const hist = vol(session, `cat ${sessionFile[0]}`);
  assert.equal(JSON.parse(hist.split("\n", 1)[0]).id, sid);
  assert.ok(hist.includes("FIRST-PROMPT-MARKER") && hist.includes("SECOND-PROMPT-MARKER"));
  assert.equal(vol(workspace, "cat /v/two.txt").trim(), "second");
  const reqs = JSON.parse(docker(["run", "--rm", "--network", net, "--entrypoint", "node", TASK_BASE, "-e",
    `fetch("http://${mockName}:18080/__requests").then(r=>r.text()).then(console.log)`]));
  const last = JSON.stringify(reqs.filter((q) => q.body).at(-2).body.messages);
  assert.ok(last.includes("FIRST-PROMPT-MARKER") && last.includes("SECOND-PROMPT-MARKER"), "restored history missing from model request");
  assert.ok(reqs.every((q) => q.url === "/__requests" || q.headers.authorization === `Bearer ${TOKEN}`));

  // 9. musl environment: the runtime cannot start; no wrapper record exists, so it is
  //    distinguishable from any task failure (those always leave wrapper-exit.json).
  vol(logs2, "rm -f /v/wrapper-exit.json", false);
  const musl = dockerTry(["run", "--rm", ...secCtx, "-v", `${rt}:/rt:ro`, "-v", `${logs2}:/logs`, MUSL, "/rt/bin/ap-run", "--prompt-file", "/x"]);
  assert.equal(musl.status, 127, `musl must reach the launcher and fail to load Node, not fail in Docker: ${musl.stderr}`);
  assert.match(musl.stderr, /\/rt\/bin\/node: not found/);
  assert.equal(vol(logs2, "ls -A /v | grep -c wrapper-exit || true").trim(), "0");
  summary.muslExitCode = musl.status;
  summary.muslStderr = musl.stderr.trim();

  console.log(JSON.stringify({ ok: true, ...summary }, null, 2));
} finally {
  cleanup();
}
