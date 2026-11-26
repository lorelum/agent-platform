import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { z } from 'zod';

type NativeRef = { server: string; file: 'mcp.json' | '.mcp.json' };
const nativeFile = z.object({
  mcpServers: z.record(z.string(), z.unknown()),
  disabledServers: z.array(z.string()).optional(),
});
const common = {
  enabled: z.boolean().optional(),
  timeout: z.number().int().nonnegative().optional(),
  requestIdFormat: z.enum(['number', 'string']).optional(),
  instructions: z.boolean().optional(),
};
const strings = z.record(z.string(), z.string()).optional();
const nativeServer = z.union([
  z.strictObject({ ...common, type: z.literal('stdio').default('stdio'), command: z.string().min(1),
    args: z.array(z.string()).optional(), cwd: z.string().optional(), env: strings }),
  z.strictObject({ ...common, type: z.enum(['http', 'sse']).default('http'),
    url: z.url({ protocol: /^https?$/ }), headers: strings }),
]);

export async function loadNativeMcp(id: string, ref: NativeRef, nativeDir: string) {
  const file = join(nativeDir, ref.file);
  const parsed = nativeFile.parse(JSON.parse(await readFile(file, 'utf8')));
  if (!Object.hasOwn(parsed.mcpServers, ref.server)) {
    throw new Error(`MCP ${id}: ${ref.server} is missing from ${ref.file}`);
  }
  const server = nativeServer.safeParse(parsed.mcpServers[ref.server]);
  if (!server.success) throw new Error(`MCP ${id}: ${ref.server} has unsupported or invalid connection settings`);
  if (server.data.enabled === false || parsed.disabledServers?.includes(ref.server)) {
    throw new Error(`MCP ${id}: ${ref.server} is disabled in ${ref.file}`);
  }
  return server.data;
}

export function nativeBinding(config: z.infer<typeof nativeServer>) {
  // Connection identity is pinned; credentials can rotate independently.
  if (config.type === 'stdio') {
    const { env, ...identity } = config;
    return { ...identity, env: Object.keys(env ?? {}).sort() };
  }
  const { headers, ...identity } = config;
  return { ...identity, headers: Object.keys(headers ?? {}).map(name => name.toLowerCase()).sort() };
}

export type NativeMcpConfig = z.infer<typeof nativeServer>;
