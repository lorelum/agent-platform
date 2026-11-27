import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { z } from 'zod';

type NativeRef = { server: string; file: 'mcp.json' | '.mcp.json' };
const nativeFile = z.object({
  mcpServers: z.record(z.string(), z.unknown()),
  disabledServers: z.array(z.string()).optional(),
});
const projectedServer = /^(?:mcp|public)-[0-9a-f]{24}$/;
const common = {
  enabled: z.boolean().optional(),
  timeout: z.number().int().nonnegative().optional(),
  requestIdFormat: z.enum(['number', 'string']).optional(),
  instructions: z.boolean().optional(),
  platformLiteral: z.literal(true).optional(),
};
const strings = z.record(z.string(), z.string()).optional();
const nativeServer = z.union([
  z.strictObject({ ...common, type: z.literal('stdio').default('stdio'), command: z.string().min(1),
    args: z.array(z.string()).optional(), cwd: z.string().optional(), env: strings }),
  z.strictObject({ ...common, type: z.enum(['http', 'sse']).default('http'),
    url: z.url({ protocol: /^https?$/ }), headers: strings }),
]);

export async function loadNativeMcp(id: string, ref: NativeRef, nativeDir: string) {
  const projection = process.env.AP_OMP_PROJECTED_MCP;
  if (projection && (ref.file !== 'mcp.json' || !projectedServer.test(ref.server))) {
    throw new Error(`MCP ${id}: ${ref.server} is not a projected server`);
  }
  const file = projection ?? join(nativeDir, ref.file);
  const parsed = nativeFile.parse(JSON.parse(await readFile(file, 'utf8')));
  if (!Object.hasOwn(parsed.mcpServers, ref.server)) {
    throw new Error(`MCP ${id}: ${ref.server} is missing from ${ref.file}`);
  }
  const server = nativeServer.safeParse(parsed.mcpServers[ref.server]);
  if (!server.success) throw new Error(`MCP ${id}: ${ref.server} has unsupported or invalid connection settings`);
  if (server.data.enabled === false || parsed.disabledServers?.includes(ref.server)) {
    throw new Error(`MCP ${id}: ${ref.server} is disabled in ${ref.file}`);
  }
  const { platformLiteral, ...connection } = server.data;
  if (platformLiteral !== true) {
    if (projection) throw new Error(`MCP ${id}: ${ref.server} lacks the projection's literal policy`);
    return connection;
  }
  if (!projectedServer.test(ref.server)) throw new Error(`MCP ${id}: invalid projected server ID`);
  return connection.type === 'stdio'
    ? { ...connection, envPolicy: 'literal' as const }
    : { ...connection, headerPolicy: 'origin-locked' as const };
}

export function nativeBinding(config: NativeMcpConfig) {
  // Connection identity is pinned; credentials can rotate independently.
  if (config.type === 'stdio') {
    const { env, ...identity } = config;
    return { ...identity, env: Object.keys(env ?? {}).sort() };
  }
  const { headers, ...identity } = config;
  return { ...identity, headers: Object.keys(headers ?? {}).map(name => name.toLowerCase()).sort() };
}

export type NativeMcpConfig = Awaited<ReturnType<typeof loadNativeMcp>>;
