#!/usr/bin/env node
// AgentPlatform Pi runtime wrapper (ADR 0020 decision 3, issue #242).
// Only: write Pi's models.json (gateway entry), copy pre-installed deps into the workspace,
// start Pi with `--print --mode json` and whitelisted args, log to disk, record the exit code.
// It does NOT unpack or validate inputs (`inputs` container, #243).
//
// Exit: Pi's code passes through; 64 = bad invocation/config, 70 = setup failed before Pi,
// 71 = wrapper-exit.json could not be written (outcome not recorded; treat as failure).
// Every wrapper-reached outcome leaves wrapper-exit.json; no record = wrapper never ran.

import { spawn } from "node:child_process";
import { chmodSync, closeSync, cpSync, lstatSync, mkdirSync, openSync, readdirSync, renameSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
// Fixed mount points (ADR 0020 decision 5). AP_ROOT only relocates them, for tests.
const ROOT = process.env.AP_ROOT ?? "";
const [WORKSPACE, SESSION, LOGS, SCRATCH] = ["workspace", "session", "logs", "scratch"].map((d) => `${ROOT}/${d}`);
const PROVIDER = "ap-gateway";
const TOKEN_ENV = "AP_EXEC_TOKEN";
// Pass-through flags (repeatable flags accumulate). A Set, not an object: `FLAGS[flag]` would
// also match inherited keys such as `constructor`.
const ALLOWED_FLAGS = new Set(["--session", "--thinking", "--tools", "--append-system-prompt", "--skill", "--extension"]);

const fail = (code, phase, msg) => Object.assign(new Error(msg), { code, phase });
const usage = (msg) => fail(64, "usage", msg);

function parseArgs(argv) {
  const piArgs = [];
  let promptFile;
  for (let i = 0; i < argv.length; i += 2) {
    const [flag, val] = [argv[i], argv[i + 1]];
    if (val === undefined) throw usage(`${flag} requires a value`);
    if (flag === "--prompt-file") promptFile = val;
    else if (ALLOWED_FLAGS.has(flag)) piArgs.push(flag, val);
    else throw usage(`argument not allowed: ${flag}`);
  }
  if (!promptFile) throw usage("--prompt-file is required");
  return [...piArgs, `@${promptFile}`];
}

function loadConfig(env) {
  const cfg = {
    baseUrl: env.AP_GATEWAY_BASE_URL,
    api: env.AP_GATEWAY_API,
    modelId: env.AP_MODEL_ID,
    workspace: WORKSPACE,
    sessionDir: SESSION,
    logDir: LOGS,
    scratch: SCRATCH,
    piCli: path.join(here, "..", "pi", "node_modules", "@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js"),
    depMap: env.AP_DEP_MAP ? JSON.parse(env.AP_DEP_MAP) : [], // [{from: /abs/image/path, to: workspace/relative}]
  };
  for (const k of ["AP_GATEWAY_BASE_URL", "AP_GATEWAY_API", "AP_MODEL_ID", TOKEN_ENV]) if (!env[k]) throw usage(`${k} is required`);
  return cfg;
}

// Copy (never link): the image rootfs is read-only but build tools write into node_modules/.cache.
function copyDeps(workspace, depMap) {
  for (const { from, to } of depMap) {
    const dest = path.resolve(workspace, to);
    if (!dest.startsWith(path.resolve(workspace) + path.sep)) throw fail(70, "setup", `dependency target escapes workspace: ${to}`);
    mkdirSync(path.dirname(dest), { recursive: true });
    // verbatimSymlinks keeps in-tree relative links (node_modules/.bin) valid.
    cpSync(from, dest, { recursive: true, verbatimSymlinks: true, errorOnExist: true, force: false });
    makeWritable(dest);
  }
}

function makeWritable(p) {
  const st = lstatSync(p);
  if (st.isSymbolicLink()) return;
  chmodSync(p, st.mode | 0o200);
  if (st.isDirectory()) for (const e of readdirSync(p)) makeWritable(path.join(p, e));
}

function record(logDir, rec) {
  mkdirSync(logDir, { recursive: true });
  const tmp = path.join(logDir, ".wrapper-exit.tmp");
  writeFileSync(tmp, JSON.stringify({ source: "wrapper", ...rec }) + "\n");
  renameSync(tmp, path.join(logDir, "wrapper-exit.json"));
}

async function run(argv, env) {
  const fds = [];
  // 结果在 try 之外落盘：pi 阶段的记录若失败，不会被 catch 改写成 setup/70（pi 实际已运行）。
  let outcome;
  try {
    const piArgs = parseArgs(argv);
    const cfg = loadConfig(env);
    const home = path.join(cfg.scratch, "home");
    const agentDir = path.join(cfg.scratch, "pi-agent");
    const tmp = path.join(cfg.scratch, "tmp");
    for (const d of [home, agentDir, tmp, cfg.sessionDir, cfg.logDir]) mkdirSync(d, { recursive: true });
    // The token is referenced by env name, never written to disk.
    const models = { providers: { [PROVIDER]: { baseUrl: cfg.baseUrl, api: cfg.api, apiKey: `$${TOKEN_ENV}`, models: [{ id: cfg.modelId }] } } };
    writeFileSync(path.join(agentDir, "models.json"), JSON.stringify(models, null, 2), { mode: 0o600 });
    copyDeps(cfg.workspace, cfg.depMap);

    fds.push(openSync(path.join(cfg.logDir, "pi.stdout.jsonl"), "a"), openSync(path.join(cfg.logDir, "pi.stderr.log"), "a"));
    const child = spawn(
      process.execPath,
      [cfg.piCli, "--print", "--mode", "json", "--provider", PROVIDER, "--model", cfg.modelId, "--session-dir", cfg.sessionDir, ...piArgs],
      {
        cwd: cfg.workspace,
        stdio: ["ignore", ...fds],
        env: { ...env, HOME: home, PI_CODING_AGENT_DIR: agentDir, TMPDIR: tmp, PI_OFFLINE: "1", PI_SKIP_VERSION_CHECK: "1", PI_TELEMETRY: "0" },
      },
    );
    const { code, signal } = await new Promise((resolve, reject) => {
      child.once("error", reject);
      child.once("close", (code, signal) => resolve({ code, signal }));
    });
    const exit = signal ? 128 + os.constants.signals[signal] : code;
    outcome = { logDir: cfg.logDir, rec: { phase: "pi", exitCode: code, signal }, exit };
  } catch (e) {
    process.stderr.write(`wrapper: ${e.message}\n`);
    const exit = e.code === 64 ? 64 : 70;
    outcome = { logDir: LOGS, rec: { phase: e.phase ?? "setup", exitCode: exit, signal: null, message: e.message }, exit };
  } finally {
    fds.forEach(closeSync);
  }
  try {
    record(outcome.logDir, outcome.rec);
  } catch (e) {
    process.stderr.write(`wrapper: cannot write wrapper-exit.json: ${e.message}\n`);
    return 71;
  }
  return outcome.exit;
}

process.exitCode = await run(process.argv.slice(2), process.env);
