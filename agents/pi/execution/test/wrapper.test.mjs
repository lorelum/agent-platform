// Wrapper behaviour tests (issue #242). Real Pi from the lockfile (installed by `npm ci` in agents/pi/execution)
// against a mock model endpoint; no real model is called. Linux only (Pi's bash tool + POSIX modes).

import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import {
  chmodSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, readlinkSync, rmSync, symlinkSync, writeFileSync,
} from "node:fs";
import os from "node:os";
import path from "node:path";
import { after, before, describe, test } from "node:test";
import { fileURLToPath } from "node:url";
import { startMock } from "./mock-model.mjs";
import { copyFileSync } from "node:fs";

const here = path.dirname(fileURLToPath(import.meta.url));
const WRAPPER_SRC = path.join(here, "..", "wrapper", "wrapper.mjs");
const PI_DIR = path.join(here, "..");
const TOKEN = "tok-exec-0123456789abcdef";
const CARD = "PRACTICE-CARD-7f3a91";

const walk = (dir) => {
  const out = [];
  for (const e of readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, e.name);
    out.push(p);
    if (e.isDirectory()) out.push(...walk(p));
  }
  return out;
};
const files = (dir) => walk(dir).filter((p) => lstatSync(p).isFile());
const jsonl = (p) => readFileSync(p, "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l));

// The wrapper finds Pi at ../pi/node_modules relative to itself (image layout); recreate that in a temp root.
function install(root, piDir) {
  mkdirSync(path.join(root, "wrapper"), { recursive: true });
  copyFileSync(WRAPPER_SRC, path.join(root, "wrapper", "wrapper.mjs"));
  symlinkSync(piDir, path.join(root, "pi"));
  return path.join(root, "wrapper", "wrapper.mjs");
}

function layout() {
  const root = mkdtempSync(path.join(os.tmpdir(), "ap-wrapper-"));
  const d = Object.fromEntries(["workspace", "session", "logs", "scratch", "inputs", "deps"].map((n) => [n, path.join(root, n)]));
  for (const p of Object.values(d)) mkdirSync(p);
  return { root, ...d, wrapper: install(root, PI_DIR) };
}

function layoutLike(l) {
  const root = mkdtempSync(path.join(os.tmpdir(), "ap-wrapper-"));
  for (const n of ["workspace", "session", "inputs"]) symlinkSync(l[n], path.join(root, n));
  mkdirSync(path.join(root, "logs"));
  return { ...l, root, logs: path.join(root, "logs"), scratch: path.join(root, "scratch"), wrapper: install(root, PI_DIR) };
}

function runWrapper(l, mock, argv, extraEnv = {}) {
  const env = {
    PATH: process.env.PATH,
    AP_ROOT: l.root,
    AP_GATEWAY_BASE_URL: mock?.url ?? "http://127.0.0.1:1/v1",
    AP_GATEWAY_API: "openai-completions",
    AP_MODEL_ID: "mock-model",
    AP_EXEC_TOKEN: TOKEN,
    ...extraEnv,
  };
  return new Promise((resolve) => {
    const c = spawn(process.execPath, [l.wrapper, ...argv], { env, stdio: ["ignore", "pipe", "pipe"] });
    let stderr = "";
    c.stderr.on("data", (b) => (stderr += b));
    c.on("close", (code, signal) => resolve({ code, signal, stderr }));
  });
}

const record = (l) => JSON.parse(readFileSync(path.join(l.logs, "wrapper-exit.json"), "utf8"));
const sessionFiles = (l) => files(l.session).filter((p) => p.endsWith(".jsonl"));

describe("wrapper with real Pi and a mock model", { skip: process.platform !== "linux" }, () => {
  let mock;
  const cleanup = [];
  before(async () => { mock = await startMock({ commands: ["echo first > one.txt", "echo second > two.txt"] }); });
  after(async () => { await mock.close(); for (const r of cleanup) rmSync(r, { recursive: true, force: true }); });
  const mk = () => { const l = layout(); cleanup.push(l.root); return l; };

  test("one Pi tool-call round: events, session, models.json, exit record", async () => {
    const l = mk();
    writeFileSync(path.join(l.inputs, "prompt.md"), "create one.txt\n");
    mock.requests.length = 0;
    const r = await runWrapper(l, mock, ["--prompt-file", path.join(l.inputs, "prompt.md")]);
    assert.equal(r.code, 0, r.stderr);
    assert.equal(readFileSync(path.join(l.workspace, "one.txt"), "utf8"), "first\n");

    const events = jsonl(path.join(l.logs, "pi.stdout.jsonl"));
    assert.equal(events[0].type, "session");
    assert.ok(events.some((e) => e.type === "tool_execution_end" && e.toolName === "bash" && e.isError === false));
    assert.ok(events.some((e) => e.type === "agent_settled"));
    assert.equal(sessionFiles(l).length, 1);

    assert.deepEqual(record(l), { source: "wrapper", phase: "pi", exitCode: 0, signal: null });
    assert.equal(mock.requests.length, 2); // tool call turn + final turn
    assert.equal(mock.requests[0].headers.authorization, `Bearer ${TOKEN}`);

    // gateway config: points at the gateway entry; the token is referenced, never stored.
    const models = readFileSync(path.join(l.scratch, "pi-agent", "models.json"), "utf8");
    assert.ok(models.includes(mock.url));
    assert.ok(!models.includes(TOKEN));
    for (const f of files(l.logs).concat(sessionFiles(l))) assert.ok(!readFileSync(f, "utf8").includes(TOKEN), `${f} leaks the token`);
  });

  test("--session resumes the same session id with full history", async () => {
    const l = mk();
    const p1 = path.join(l.inputs, "p1.md");
    const p2 = path.join(l.inputs, "p2.md");
    writeFileSync(p1, "FIRST-PROMPT-MARKER\n");
    writeFileSync(p2, "SECOND-PROMPT-MARKER\n");
    assert.equal((await runWrapper(l, mock, ["--prompt-file", p1])).code, 0);
    const [file] = sessionFiles(l);
    const id = jsonl(file)[0].id;
    const before = jsonl(file).length;
    // different "Pod": same workspace/session/inputs volumes, fresh logs and scratch
    const l2 = layoutLike(l);

    mock.requests.length = 0;
    const r = await runWrapper(l2, mock, ["--prompt-file", p2, "--session", id]);
    assert.equal(r.code, 0, r.stderr);

    assert.equal(sessionFiles(l).length, 1, "resume must not create a second session file");
    const entries = jsonl(file);
    assert.equal(entries[0].id, id);
    assert.ok(entries.length > before);
    const text = readFileSync(file, "utf8");
    assert.ok(text.includes("FIRST-PROMPT-MARKER") && text.includes("SECOND-PROMPT-MARKER"));
    assert.equal(jsonl(path.join(l2.logs, "pi.stdout.jsonl"))[0].id, id);
    // the model request carries the restored history, not just the new prompt
    const sent = JSON.stringify(mock.requests[0].body.messages);
    assert.ok(sent.includes("FIRST-PROMPT-MARKER") && sent.includes("SECOND-PROMPT-MARKER"));
    assert.equal(readFileSync(path.join(l.workspace, "two.txt"), "utf8"), "second\n");
  });

  test("runtime card: in session and event stream, never in workspace", async () => {
    const l = mk();
    const prompt = path.join(l.inputs, "prompt.md");
    const card = path.join(l.inputs, "card.md");
    writeFileSync(prompt, "do it\n");
    writeFileSync(card, `${CARD}\n`);
    const r = await runWrapper(l, mock, ["--prompt-file", prompt, "--append-system-prompt", card]);
    assert.equal(r.code, 0, r.stderr);
    assert.ok(readFileSync(path.join(l.logs, "pi.stdout.jsonl"), "utf8").includes(CARD), "card expected in event stream");
    assert.ok(readFileSync(sessionFiles(l)[0], "utf8").includes(CARD), "card expected in session");
    for (const f of files(l.workspace)) assert.ok(!readFileSync(f, "utf8").includes(CARD), `${f} contains the card`);
  });

  test("dependency map: copied (not linked), writable, HOME/tmp/agent dir stay out of artifact dirs", async () => {
    const l = mk();
    const nm = path.join(l.deps, "app", "node_modules");
    mkdirSync(path.join(nm, "foo"), { recursive: true });
    mkdirSync(path.join(nm, ".bin"));
    writeFileSync(path.join(nm, "foo", "index.js"), "module.exports = 1\n");
    symlinkSync("../foo/index.js", path.join(nm, ".bin", "foo"));
    chmodSync(path.join(nm, "foo", "index.js"), 0o444);
    chmodSync(path.join(nm, "foo"), 0o555); // image-style read-only tree
    const prompt = path.join(l.inputs, "prompt.md");
    writeFileSync(prompt, "x\n");
    const cmd = 'printf "%s\\n" "$HOME" "$PI_CODING_AGENT_DIR" "$TMPDIR" > "$TMPDIR/env.txt"; echo h > "$HOME/h.txt"; echo b > app/node_modules/.cache-probe; echo r > result.txt';
    const m = await startMock({ commands: [cmd] });
    try {
      const r = await runWrapper(l, m, ["--prompt-file", prompt], { AP_DEP_MAP: JSON.stringify([{ from: nm, to: "app/node_modules" }]) });
      assert.equal(r.code, 0, r.stderr);
    } finally {
      await m.close();
      chmodSync(path.join(nm, "foo"), 0o755);
    }
    const dest = path.join(l.workspace, "app", "node_modules");
    assert.ok(lstatSync(dest).isDirectory() && !lstatSync(dest).isSymbolicLink());
    assert.ok(lstatSync(path.join(dest, "foo", "index.js")).isFile());
    assert.equal(readlinkSync(path.join(dest, ".bin", "foo")), "../foo/index.js", "in-tree link stays relative");
    assert.ok(existsSync(path.join(dest, ".cache-probe")), "copied tree must be writable");

    const [home, agentDir, tmp] = readFileSync(path.join(l.scratch, "tmp", "env.txt"), "utf8").trim().split("\n");
    for (const dir of [home, agentDir, tmp]) {
      assert.ok(dir.startsWith(l.scratch + path.sep), `${dir} must live under scratch`);
      for (const art of [l.workspace, l.session, l.logs]) assert.ok(!dir.startsWith(art + path.sep) && dir !== art);
    }
    // what the task wrote to HOME/tmp is nowhere in the candidate directories
    for (const art of [l.workspace, l.session, l.logs]) {
      for (const f of files(art)) assert.ok(!["h.txt", "env.txt", "models.json"].includes(path.basename(f)), `${f} leaked from scratch`);
    }
    // workspace holds only the task's result and the mapped dependency tree
    const top = readdirSync(l.workspace).sort();
    assert.deepEqual(top, ["app", "result.txt"]);
  });

  test("Pi exit code and signal are recorded with their source", async () => {
    const l = mk();
    const prompt = path.join(l.inputs, "prompt.md");
    writeFileSync(prompt, "x\n");
    // fake Pi at the location the wrapper resolves (../pi/node_modules/.../cli.js relative to itself)
    const fakePi = path.join(l.root, "fake-pi");
    const cli = path.join(fakePi, "node_modules", "@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js");
    mkdirSync(path.dirname(cli), { recursive: true });
    const fakeWrapper = install(path.join(l.root, "fake-root"), fakePi);
    writeFileSync(cli, "process.exit(3)\n");
    let r = await runWrapper({ ...l, wrapper: fakeWrapper }, null, ["--prompt-file", prompt]);
    assert.equal(r.code, 3);
    assert.deepEqual(record(l), { source: "wrapper", phase: "pi", exitCode: 3, signal: null });

    writeFileSync(cli, "process.kill(process.pid, 'SIGKILL')\n");
    r = await runWrapper({ ...l, wrapper: fakeWrapper }, null, ["--prompt-file", prompt]);
    assert.equal(r.code, 137);
    assert.deepEqual(record(l), { source: "wrapper", phase: "pi", exitCode: null, signal: "SIGKILL" });
  });

  test("invalid invocations fail before Pi starts and leave a usage/setup record", async () => {
    const l = mk();
    const prompt = path.join(l.inputs, "prompt.md");
    writeFileSync(prompt, "x\n");
    const cases = [
      { argv: ["--prompt-file", prompt, "--bash-init", "x"], code: 64, phase: "usage" },
      { argv: [], code: 64, phase: "usage" },
      { argv: ["--prompt-file", prompt], env: { AP_DEP_MAP: JSON.stringify([{ from: "/x", to: "../escape" }]) }, code: 70, phase: "setup" },
      { argv: ["--prompt-file", prompt], env: { AP_DEP_MAP: JSON.stringify([{ from: "/does/not/exist", to: "app/nm" }]) }, code: 70, phase: "setup" },
    ];
    for (const c of cases) {
      rmSync(path.join(l.logs, "pi.stdout.jsonl"), { force: true });
      const r = await runWrapper(l, null, c.argv, c.env);
      assert.equal(r.code, c.code, JSON.stringify(c));
      const rec = record(l);
      assert.equal(rec.phase, c.phase);
      assert.equal(rec.source, "wrapper");
      assert.ok(!existsSync(path.join(l.logs, "pi.stdout.jsonl")), "Pi must not have started");
    }
  });

  test("record failure after Pi ran gets its own exit code (71), not a rewritten setup failure", async () => {
    const l = mk();
    const prompt = path.join(l.inputs, "prompt.md");
    writeFileSync(prompt, "x\n");
    // wrapper-exit.json 被一个非空目录占住：原子替换必然失败。
    mkdirSync(path.join(l.logs, "wrapper-exit.json"));
    writeFileSync(path.join(l.logs, "wrapper-exit.json", "keep"), "");
    const r = await runWrapper(l, mock, ["--prompt-file", prompt]);
    assert.equal(r.code, 71, r.stderr);
    assert.match(r.stderr, /wrapper-exit\.json/);
  });

  test("flag names that match inherited Object keys are rejected, not passed to Pi", async () => {
    const l = mk();
    const prompt = path.join(l.inputs, "prompt.md");
    writeFileSync(prompt, "x\n");
    for (const flag of ["constructor", "toString", "__proto__"]) {
      rmSync(path.join(l.logs, "pi.stdout.jsonl"), { force: true });
      const r = await runWrapper(l, null, ["--prompt-file", prompt, flag, "x"], undefined);
      assert.equal(r.code, 64, flag);
      assert.equal(record(l).phase, "usage");
      assert.ok(!existsSync(path.join(l.logs, "pi.stdout.jsonl")), "Pi must not have started");
    }
  });
});
