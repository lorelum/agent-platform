import type { AgentToolResult } from '@oh-my-pi/pi-agent-core';
import type { CustomTool } from '@oh-my-pi/pi-coding-agent/extensibility/custom-tools/types';
import { webSearchSchema } from '@oh-my-pi/pi-coding-agent/web/search/index';

export function webSearchTool(
  execute: (name: string, callId: string, params: unknown, signal?: AbortSignal) => Promise<AgentToolResult<unknown>>,
): CustomTool {
  return {
    name: 'web_search', label: 'Web Search', description: 'Search the web for up-to-date information.',
    parameters: webSearchSchema, strict: true, loadMode: 'essential',
    execute: (callId, params, _update, _ctx, signal) => execute('web_search', callId, params, signal),
  };
}
