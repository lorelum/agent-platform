import { loadCustomTools } from '@oh-my-pi/pi-coding-agent/extensibility/custom-tools/loader';
import { disposeLocalMcpHost } from '@oh-my-pi/pi-coding-agent/mcp/host/local';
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
  const unavailable: string[] = [];
  const configs: Record<string, MCPServerConfig> = {};
  for (const { id, config } of selection.mcp) {
    try {
      configs[id] = 'native' in config ? config.native
        : config.type === 'http'
        ? { type: 'http', url: config.url, headers: readEnvironment(config.headersFrom, id), headerPolicy: 'origin-locked' }
        : { type: 'stdio', command: config.command, args: config.args, cwd: config.cwd,
            env: readEnvironment(config.envFrom, id), envPolicy: 'literal' };
    } catch (error) {
      unavailable.push(error instanceof Error ? error.message : `MCP ${id}：连接参数不可用`);
    }
  }
  const reserved = [...Object.keys(BUILTIN_TOOLS), ...SPECIAL_TOOL_NAMES];
  const names = new Set(reserved);
  function register(name: string, label: string) {
    if (names.has(name)) {
      unavailable.push(`${label}：工具名 ${name} 冲突`);
      return false;
    }
    names.add(name);
    return true;
  }
  const customTools = [];
  for (const { id, path } of selection.customTools) {
    try {
      const loaded = await loadCustomTools([{ path }], cwd, reserved);
      const selected = loaded.tools.find(({ tool }) => tool.name === id);
      if (loaded.errors.length || !selected) {
        unavailable.push(`工具 ${id}：模块加载失败`);
      } else if (register(selected.tool.name, `工具 ${id}`)) {
        customTools.push(selected.tool);
      }
    } catch {
      unavailable.push(`工具 ${id}：模块加载失败`);
    }
  }

  const mcp = Object.keys(configs).length ? new MCPManager(cwd, async () => ({ configs: {}, sources: {}, exaApiKeys: [] })) : undefined;
  async function dispose() {
    if (!mcp) return;
    try {
      await mcp.disconnectAll();
    } finally {
      await disposeLocalMcpHost();
    }
  }
  try {
    const result = await mcp?.connectServers(configs, {}, undefined, 12000);
    const mcpTools = [];
    for (const { id, tools } of selection.mcp) {
      if (!Object.hasOwn(configs, id)) continue;
      if (!result?.connectedServers.includes(id)) {
        unavailable.push(`MCP ${id}：连接失败`);
        continue;
      }
      for (const name of tools) {
        const tool = result.tools.find(tool => tool.mcpServerName === id && tool.mcpToolName === name);
        const label = `MCP ${id}/${name}`;
        if (!tool) {
          unavailable.push(`${label}：服务未提供该工具`);
        } else if (register(tool.name, label)) {
          mcpTools.push(tool);
        }
      }
    }
    return {
      customTools, mcpTools, tools: [...customTools, ...mcpTools], unavailable,
      connectedServers: () => mcp?.getConnectedServers() ?? [],
      dispose,
    };
  } catch (error) {
    await dispose();
    throw error;
  }
}
