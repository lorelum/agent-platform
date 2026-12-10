import { readFileSync, writeSync } from 'node:fs';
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
import { webSearchTool } from './native-web-search';

const work = '/run/agent/work';

export class UnsupportedNativeTool extends Error {}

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
    const tool = sdkTool(name);
    return {
      name, label: tool.label, description: tool.description, parameters: tool.parameters,
      loadMode: 'essential',
      execute: (callId, params, _update, _ctx, signal) => execute(name, callId, params, signal),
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
