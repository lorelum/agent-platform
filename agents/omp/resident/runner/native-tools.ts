import { readFileSync } from 'node:fs';
import { createInterface } from 'node:readline';
import type { AgentTool, AgentToolResult } from '@oh-my-pi/pi-agent-core';
import { validateAgentToolArguments } from '@oh-my-pi/pi-agent-core/tool-arguments';
import { Settings } from '@oh-my-pi/pi-coding-agent/config/settings';
import { EditTool } from '@oh-my-pi/pi-coding-agent/edit';
import type { CustomTool } from '@oh-my-pi/pi-coding-agent/extensibility/custom-tools/types';
import { AstGrepTool } from '@oh-my-pi/pi-coding-agent/tools/ast-grep';
import { GlobTool } from '@oh-my-pi/pi-coding-agent/tools/glob';
import { GrepTool } from '@oh-my-pi/pi-coding-agent/tools/grep';
import { BashTool } from '@oh-my-pi/pi-coding-agent/tools/bash';
import { ReadTool } from '@oh-my-pi/pi-coding-agent/tools/read';
import { WriteTool } from '@oh-my-pi/pi-coding-agent/tools/write';
import { createReadonlyLsp } from './native-lsp';
import { webFetchTool, webSearchTool } from './native-web-search';

const work = '/run/agent/work';

export class UnsupportedNativeTool extends Error {}

function sdkTool(name: string): AgentTool {
  const session = {
    cwd: work, hasUI: false, enableLsp: false, timedPromotion: false,
    getSessionFile: () => null, getSessionSpawns: () => null,
    settings: Settings.isolated(),
    isToolActive: () => false,
  };
  switch (name) {
    case 'read': return new ReadTool(session);
    case 'write': return new WriteTool(session);
    case 'edit': return new EditTool(session);
    case 'bash': return new BashTool(session);
    case 'glob': return new GlobTool(session, { rootPathAlias: true });
    case 'grep': return new GrepTool(session);
    case 'ast_grep': return new AstGrepTool(session);
    case 'lsp': return createReadonlyLsp(session);
    default: throw new UnsupportedNativeTool('Unsupported native tool');
  }
}

export function nativeTools(
  names: readonly string[],
  execute: (name: string, callId: string, params: unknown, signal?: AbortSignal) => Promise<AgentToolResult<unknown>>,
): CustomTool[] {
  return names.map(name => {
    if (name === 'web_search') return webSearchTool(execute);
    if (name === 'web_fetch') return webFetchTool(execute);
    const tool = sdkTool(name);
    return {
      name, label: tool.label, description: tool.description, parameters: tool.parameters,
      loadMode: 'essential',
      execute: (callId, params, _update, _ctx, signal) => execute(name, callId, params, signal),
    };
  });
}

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function writeStdout(data: string): Promise<void> {
  const { promise, resolve, reject } = Promise.withResolvers<void>();
  process.stdout.write(data, err => err ? reject(err) : resolve());
  return promise;
}

if (import.meta.main) {
  console.log = console.info = console.debug = console.error.bind(console);
  if (process.argv.includes('--worker')) {
    const tools = new Map<string, AgentTool>();
    const rl = createInterface({ input: process.stdin, crlfDelay: Infinity });
    try {
      for await (const line of rl) {
        if (!line.trim()) continue;
        let id = '';
        try {
          const req: unknown = JSON.parse(line);
          if (!isObject(req)) throw new Error('Invalid native tool request');
          if (typeof req.id === 'string') id = req.id;
          if (!id || typeof req.name !== 'string' || typeof req.toolCallId !== 'string') {
            throw new Error('Invalid native tool request');
          }
          let tool = tools.get(req.name);
          if (!tool) {
            tool = sdkTool(req.name);
            tools.set(req.name, tool);
          }
          const validated = validateAgentToolArguments(
            tool,
            { type: 'toolCall', id: req.toolCallId, name: req.name, arguments: req.params },
            'parsed',
          );
          const result = await tool.execute(req.toolCallId, validated);
          await writeStdout(JSON.stringify({ id, result }) + '\n');
        } catch (error) {
          await writeStdout(JSON.stringify({ id, error: error instanceof Error ? error.message : 'Native tool failed' }) + '\n');
        }
      }
    } finally {
      rl.close();
    }
    process.exit(0);
  }
  try {
    const { name, toolCallId, params } = JSON.parse(readFileSync(0, 'utf8'));
    const tool = sdkTool(name);
    const validated = validateAgentToolArguments(tool, { type: 'toolCall', id: toolCallId, name, arguments: params }, 'parsed');
    const result = await tool.execute(toolCallId, validated);
    await writeStdout(JSON.stringify({ result }));
  } catch (error) {
    await writeStdout(JSON.stringify({ error: error instanceof Error ? error.message : 'Native tool failed' }));
  }
  process.exit(0);
}
