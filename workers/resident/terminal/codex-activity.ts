#!/usr/local/bin/node
import { lstatSync, mkdirSync, readFileSync } from 'node:fs';
import { request } from 'node:http';
import { homedir } from 'node:os';
import { join } from 'node:path';
import {
  agentHooksAreInstalled, buildAgentHookShellCommand, buildAgentHookWindowsCommand,
  installAgentHooks, uninstallAgentHooks,
} from './stock-hooks/terminal/agent-hooks/agent-hook-installer.js';
import { codexAgentHookProvider as provider } from './stock-hooks/terminal/agent-hooks/codex/codex.js';

const socketPath = '/run/ap-worker-terminal/activity.sock';

function readHooks(path: string): string | undefined {
  const info = lstatSync(path, { throwIfNoEntry: false });
  if (!info) return undefined;
  if (!info.isFile() || info.nlink !== 1 || info.size > 256 * 1024) {
    throw new Error('Unsafe Codex terminal hook file');
  }
  return readFileSync(path, 'utf8');
}

function record(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

// The upstream formatter owns the transform. Refuse marker collisions instead
// of treating a user command containing the upstream marker as ours to remove.
function inspect(raw: string | undefined): number {
  if (raw === undefined) return 0;
  const config: unknown = JSON.parse(raw);
  if (!record(config) || (config.hooks !== undefined && !record(config.hooks))) {
    throw new Error('Invalid Codex terminal hook file');
  }
  const hooks = record(config.hooks) ? config.hooks : {};
  let managed = 0;
  for (const event of provider.events) {
    const groups = hooks[event.event];
    if (groups === undefined) continue;
    if (!Array.isArray(groups)) throw new Error('Invalid Codex terminal hook groups');
    for (const group of groups) {
      if (!record(group) || !Array.isArray(group.hooks) || !group.hooks.length) {
        throw new Error('Invalid Codex terminal hook group');
      }
      for (const hook of group.hooks) {
        if (!record(hook)) throw new Error('Invalid Codex terminal hook');
        if (![hook.command, hook.commandWindows, hook.command_windows].some(value =>
          typeof value === 'string' && value.includes(provider.install.hookMarker))) continue;
        if (hook.type !== 'command' || hook.command !== buildAgentHookShellCommand(provider, event) ||
            hook.commandWindows !== buildAgentHookWindowsCommand(provider, event) || hook.command_windows !== undefined ||
            hook.timeout !== 10 || Object.keys(hook).length !== 4 ||
            group.matcher !== '' || group.hooks.length !== 1 || Object.keys(group).length !== 2) {
          throw new Error('Codex terminal hook marker conflict');
        }
        managed++;
      }
    }
  }
  return managed;
}

function configure(enable: boolean): void {
  const configDir = process.env.CODEX_HOME || join(homedir(), '.codex');
  if (enable) mkdirSync(configDir, { recursive: true, mode: 0o700 });
  const root = lstatSync(configDir, { throwIfNoEntry: false });
  if (!root && !enable) return;
  if (!root?.isDirectory()) throw new Error('Unsafe Codex terminal configuration root');
  const file = join(configDir, 'hooks.json');
  const before = inspect(readHooks(file));
  if (enable) {
    installAgentHooks(provider, { configDir });
    if (inspect(readHooks(file)) !== provider.events.length || !agentHooksAreInstalled(provider, { configDir })) {
      throw new Error('Codex terminal hook installation unconfirmed');
    }
  } else if (before !== 0) {
    uninstallAgentHooks(provider, { configDir });
    if (inspect(readHooks(file)) !== 0) throw new Error('Codex terminal hook removal unconfirmed');
  }
}

async function report(event: string): Promise<void> {
  const bindingPath = process.env.PASEO_ACTIVITY_BINDING;
  if (!bindingPath) return;
  const state = await provider.resolveActivity({ event, input: { read: async () => null } });
  if (!state) return;
  const binding: unknown = JSON.parse(readFileSync(bindingPath, 'utf8'));
  if (!record(binding) || typeof binding.terminalId !== 'string' || binding.terminalId !== process.env.PASEO_TERMINAL_ID ||
      typeof binding.token !== 'string') return;
  const body = JSON.stringify({ terminalId: binding.terminalId, token: binding.token, state });
  const { promise, resolve } = Promise.withResolvers<void>();
  const req = request({ socketPath, path: '/activity', method: 'POST', agent: false,
    signal: AbortSignal.timeout(500), headers: { 'content-type': 'application/json', 'content-length': Buffer.byteLength(body) },
  }, res => { res.resume(); res.once('end', resolve); res.once('close', () => resolve()); });
  req.once('error', () => resolve());
  req.end(body);
  await promise;
}

const args = process.argv.slice(2);
if (args.length === 1 && (args[0] === 'install' || args[0] === 'uninstall')) {
  try { configure(args[0] === 'install'); } catch { process.exitCode = 1; }
} else if (args.length === 3 && args[0] === 'hooks' && args[1] === 'codex') {
  // Match stock hooks: delivery failure must not fail a Codex event.
  await report(args[2]).catch(() => undefined);
} else {
  process.exitCode = 2;
}
