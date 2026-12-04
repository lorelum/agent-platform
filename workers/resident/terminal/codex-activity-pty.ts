import { mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { registerHooks } from 'node:module';
import { posix } from 'node:path';
import { spawn as spawnWorkspacePty } from './ap-pty.mjs';

const workerURL = new URL('./terminal-worker.mjs', import.meta.url).href;
const activityRoot = '/run/ap-worker-terminal/codex';
const mode = '--codex-activity-v1';
const boundMode = '--codex-activity-bound-v1';

registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === 'node-pty' && context.parentURL === workerURL) {
      return { url: import.meta.url, shortCircuit: true };
    }
    return nextResolve(specifier, context);
  },
});

type SpawnOptions = {
  cwd: string;
  rows: number;
  cols: number;
  env?: Record<string, string>;
};

export function spawn(command: string, args: string[], options: SpawnOptions) {
  if (args?.[1] === boundMode) throw new Error('Reserved Codex terminal launch');
  if (args?.[1] !== mode) return spawnWorkspacePty(command, args, options);

  const terminalId = options.env?.PASEO_TERMINAL_ID ?? '';
  const token = options.env?.PASEO_ACTIVITY_TOKEN;
  if (!/^[A-Za-z0-9_-]{1,80}$/.test(terminalId) ||
      typeof token !== 'string' || !/^[A-Za-z0-9_-]{43}$/.test(token)) {
    throw new Error('Invalid Codex terminal activity binding');
  }
  let epoch: string;
  try {
    epoch = readFileSync(`${activityRoot}/enabled`, 'utf8');
  } catch {
    throw new Error('Codex terminal activity hooks are not enabled on this Pod');
  }
  const runtimeHome = process.env.AP_TERMINAL_RUNTIME_HOME;
  if (!/^[A-Z2-7]{26}$/.test(epoch) || !runtimeHome) throw new Error('Invalid Codex terminal activity installation');
  const directory = posix.join(runtimeHome, 'activity');
  mkdirSync(directory, { recursive: true, mode: 0o700 });
  const binding = posix.join(directory, terminalId);
  writeFileSync(binding, JSON.stringify({ terminalId, token, epoch }), { flag: 'wx', mode: 0o600 });
  try {
    // Only the launcher can attach the trusted binding to the native command.
    const pty = spawnWorkspacePty(command, [args[0], boundMode, binding, ...args.slice(2)], options);
    pty.onExit(() => rmSync(binding, { force: true }));
    return pty;
  } catch (error) {
    rmSync(binding, { force: true });
    throw error;
  }
}
