import { loadCustomTools } from '@oh-my-pi/pi-coding-agent/extensibility/custom-tools/loader';
import { MCPManager } from '@oh-my-pi/pi-coding-agent/mcp/manager';
import type { MCPServerConfig } from '@oh-my-pi/pi-coding-agent/mcp/types';
import { BUILTIN_TOOLS, SPECIAL_TOOL_NAMES } from '@oh-my-pi/pi-coding-agent/tools';
import type { AssemblySelection } from '../server/assembly-config.ts';

function readEnvironment(refs: Record<string, string> | undefined, serverId: string) {
  return Object.fromEntries(Object.entries(refs ?? {}).map(([key, name]) => {
    const value = process.env[name];
    if (!value) throw new Error(`MCP ${serverId} requires environment variable ${name}`);
    return [key, value];
  }));
}

export async function assembleTools(selection: AssemblySelection, cwd: string) {
  const configs: Record<string, MCPServerConfig> = Object.fromEntries(
    selection.mcp.map(({ id, config }): [string, MCPServerConfig] => {
      if ('native' in config) return [id, config.native];
      if (config.type === 'http') {
        return [id, { type: 'http', url: config.url, headers: readEnvironment(config.headersFrom, id), headerPolicy: 'origin-locked' }];
      }
      return [id, { type: 'stdio', command: config.command, args: config.args, cwd: config.cwd,
        env: readEnvironment(config.envFrom, id), envPolicy: 'literal' }];
    }),
  );
  const reserved = [...Object.keys(BUILTIN_TOOLS), ...SPECIAL_TOOL_NAMES];
  const customTools = [];
  for (const { id, path } of selection.customTools) {
    const loaded = await loadCustomTools([{ path }], cwd, reserved);
    const selected = loaded.tools.find(({ tool }) => tool.name === id);
    if (loaded.errors.length || !selected) throw new Error(`Custom tool ${id} could not be loaded from ${path}`);
    customTools.push(selected.tool);
  }

  const mcp = selection.mcp.length ? new MCPManager(cwd, async () => ({ configs: {}, sources: {}, exaApiKeys: [] })) : undefined;
  try {
    const result = await mcp?.connectServers(configs, {}, undefined, 12000);
    const mcpTools = selection.mcp.flatMap(({ id, tools }) => {
      if (!result?.connectedServers.includes(id)) throw new Error(`MCP server ${id} did not connect`);
      return tools.map(name => {
        const tool = result.tools.find(tool => tool.mcpServerName === id && tool.mcpToolName === name);
        if (!tool) throw new Error(`MCP server ${id} does not expose tool ${name}`);
        return tool;
      });
    });
    const tools = [...customTools, ...mcpTools];
    const names = new Set(reserved);
    for (const { name } of tools) {
      if (names.has(name)) throw new Error(`Assembled tool name ${name} conflicts with another tool`);
      names.add(name);
    }
    return {
      customTools, mcpTools, tools,
      connectedServers: () => mcp?.getConnectedServers() ?? [],
      dispose: () => mcp?.disconnectAll(),
    };
  } catch (error) {
    await mcp?.disconnectAll();
    throw error;
  }
}
