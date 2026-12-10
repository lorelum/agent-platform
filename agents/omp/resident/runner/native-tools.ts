import { execFile } from 'node:child_process';
import { readFileSync, writeSync } from 'node:fs';
import type { AgentTool, AgentToolResult } from '@oh-my-pi/pi-agent-core';
import { validateAgentToolArguments } from '@oh-my-pi/pi-agent-core/tool-arguments';
import { Settings } from '@oh-my-pi/pi-coding-agent/config/settings';
import { EditTool } from '@oh-my-pi/pi-coding-agent/edit';
import type { CustomTool } from '@oh-my-pi/pi-coding-agent/extensibility/custom-tools/types';
import { BashTool } from '@oh-my-pi/pi-coding-agent/tools/bash';
import { ReadTool } from '@oh-my-pi/pi-coding-agent/tools/read';
import { WriteTool } from '@oh-my-pi/pi-coding-agent/tools/write';

const work = '/run/agent/work';
const omp = '/opt/agents/omp';
const entry = `${omp}/runner/native-tools.ts`;
const bwrap = '/usr/libexec/worker-bridge/bwrap';
const toolEnvironment = {
  HOME: '/tmp', TMPDIR: '/tmp', LANG: 'C.UTF-8', PATH: '/usr/bin:/bin',
  XDG_CONFIG_HOME: '/tmp/config', XDG_DATA_HOME: '/tmp/data',
  XDG_CACHE_HOME: '/tmp/cache', XDG_STATE_HOME: '/tmp/state',
};

function sdkTool(name: string): AgentTool {
  const session = {
    cwd: work, hasUI: false, enableLsp: false,
    getSessionFile: () => null, getSessionSpawns: () => null,
    settings: Settings.isolated({ 'async.enabled': false, 'bash.autoBackground.enabled': false }),
    isToolActive: () => false,
  };
  switch (name) {
    case 'read': return new ReadTool(session);
    case 'write': return new WriteTool(session);
    case 'edit': return new EditTool(session);
    case 'bash': return new BashTool(session);
    default: throw new Error('Unsupported native tool');
  }
}

function executeIsolated(name: string, toolCallId: string, params: unknown, signal?: AbortSignal): Promise<AgentToolResult<unknown>> {
  const args = [
    '--unshare-user', '--unshare-pid', '--unshare-net', '--unshare-ipc', '--disable-userns', '--die-with-parent',
    '--dev', '/dev', '--proc', '/proc', '--tmpfs', '/tmp',
    '--ro-bind', '/usr/bin', '/usr/bin', '--ro-bind', '/usr/lib', '/usr/lib',
    '--symlink', 'usr/lib', '/lib', '--symlink', 'usr/lib64', '/lib64', '--symlink', 'usr/bin', '/bin',
    '--ro-bind', '/usr/lib64', '/usr/lib64',
    '--ro-bind', `${omp}/bin/bun`, `${omp}/bin/bun`,
    '--ro-bind', `${omp}/node_modules`, `${omp}/node_modules`,
    '--ro-bind', entry, entry,
    '--bind', work, work, '--chdir', work, '--',
    `${omp}/bin/bun`, 'run', '--no-env-file', entry,
  ];
  const { promise, resolve, reject } = Promise.withResolvers<AgentToolResult<unknown>>();
  const child = execFile(bwrap, args, { env: toolEnvironment, signal, timeout: 120_000, maxBuffer: 4 << 20 }, (err, stdout) => {
    if (err) {
      reject(new Error('Native tool executor unavailable'));
      return;
    }
    try {
      const reply = JSON.parse(stdout);
      if (typeof reply.error === 'string') reject(new Error(reply.error));
      else if (Array.isArray(reply.result?.content)) resolve(reply.result);
      else reject(new Error('Invalid native tool executor response'));
    } catch {
      reject(new Error('Invalid native tool executor response'));
    }
  });
  child.stdin?.on('error', () => { /* Exit is reported by execFile. */ });
  child.stdin?.end(JSON.stringify({ name, toolCallId, params }));
  return promise;
}

export function nativeTools(names: readonly string[]): CustomTool[] {
  return names.map(name => {
    const tool = sdkTool(name);
    return {
      name, label: tool.label, description: tool.description, parameters: tool.parameters,
      loadMode: 'essential',
      execute: (toolCallId, params, _update, _ctx, signal) => executeIsolated(name, toolCallId, params, signal),
    };
  });
}

if (import.meta.main) {
  console.log = console.info = console.debug = console.error.bind(console);
  try {
    const { name, toolCallId, params } = JSON.parse(readFileSync(0, 'utf8'));
    const tool = sdkTool(name);
    const validated = validateAgentToolArguments(tool, { type: 'toolCall', id: toolCallId, name, arguments: params }, 'parsed');
    const result = await tool.execute(toolCallId, validated);
    writeSync(1, JSON.stringify({ result }));
  } catch (error) {
    writeSync(1, JSON.stringify({ error: error instanceof Error ? error.message : 'Native tool failed' }));
  }
  process.exit(0);
}
