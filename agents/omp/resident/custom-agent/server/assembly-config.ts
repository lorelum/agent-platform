import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { dirname, join, resolve } from 'node:path';
import { parse } from 'yaml';
import { z } from 'zod';
import { capabilityId, type AgentDefinition } from '../shared/agent-definition.ts';

const envRefs = z.record(z.string().min(1), z.string().regex(/^[A-Za-z_][A-Za-z0-9_]*$/)).optional();
const mcpServer = z.discriminatedUnion('type', [
  z.strictObject({ type: z.literal('stdio'), command: z.string().min(1), args: z.array(z.string()).optional(), envFrom: envRefs }),
  z.strictObject({ type: z.literal('http'), url: z.url({ protocol: /^https?$/ }), headersFrom: envRefs }),
]);
const catalog = z.strictObject({
  mcp: z.record(capabilityId, z.unknown()).optional(),
  customTools: z.record(capabilityId, z.unknown()).optional(),
});

export interface AssemblySelection {
  customTools: { id: string; path: string; digest: string }[];
  mcp: { id: string; config: z.infer<typeof mcpServer>; tools: string[] }[];
}

export async function resolveAssembly(root: string, definition: AgentDefinition): Promise<AssemblySelection> {
  const toolIds = [...new Set(definition.customTools)];
  const servers = Object.entries(definition.mcp ?? {});
  if (!toolIds.length && !servers.length) return { customTools: [], mcp: [] };

  const filename = join(dirname(root), 'assembly.yaml');
  const entries = catalog.parse(parse(await readFile(filename, 'utf8')));
  const mcp = servers.map(([id, tools]) => {
    if (!Object.hasOwn(entries.mcp ?? {}, id)) throw new Error(`MCP server ${id} is missing from assembly.yaml`);
    return { id, config: mcpServer.parse(entries.mcp?.[id]), tools: [...new Set(tools)] };
  });
  const customTools = await Promise.all(toolIds.map(async id => {
    if (!Object.hasOwn(entries.customTools ?? {}, id)) throw new Error(`Custom tool ${id} is missing from assembly.yaml`);
    const path = resolve(dirname(filename), z.string().min(1).parse(entries.customTools?.[id]));
    const digest = createHash('sha256').update(await readFile(path)).digest('hex');
    return { id, path, digest };
  }));
  return { customTools, mcp };
}
