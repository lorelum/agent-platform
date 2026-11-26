import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { dirname, join, resolve } from 'node:path';
import { parse } from 'yaml';
import { z } from 'zod';
import { capabilityId, type AgentDefinition } from '../shared/agent-definition.ts';
import { loadNativeMcp, nativeBinding, type NativeMcpConfig } from './native-mcp.ts';

const envRefs = z.record(z.string().min(1), z.string().regex(/^[A-Za-z_][A-Za-z0-9_]*$/)).optional();
const mcpServer = z.discriminatedUnion('type', [
  z.strictObject({ type: z.literal('stdio'), command: z.string().min(1), args: z.array(z.string()).optional(),
    cwd: z.string().min(1).optional(), envFrom: envRefs }),
  z.strictObject({ type: z.literal('http'), url: z.url({ protocol: /^https?$/ }), headersFrom: envRefs }),
]);
const nativeRef = z.strictObject({
  from: z.literal('omp-native'),
  server: z.string().min(1),
  file: z.enum(['mcp.json', '.mcp.json']).default('mcp.json'),
});
const sourceConfig = z.union([mcpServer, nativeRef]);
const assetPath = z.string().min(1);
const asset = z.union([assetPath, z.strictObject({ path: assetPath, files: z.array(assetPath).optional() })]);
const catalog = z.strictObject({
  skills: z.record(capabilityId, z.unknown()).optional(),
  mcp: z.record(capabilityId, z.unknown()).optional(),
  customTools: z.record(capabilityId, z.unknown()).optional(),
});

export interface AssemblySelection {
  skills: { id: string; path: string; text: string }[];
  customTools: { id: string; path: string }[];
  mcp: { id: string; config: z.infer<typeof mcpServer> | { native: NativeMcpConfig }; tools: string[] }[];
}

export async function resolveAssembly(root: string, definition: AgentDefinition, nativeDir: string) {
  const skillIds = [...new Set(definition.skills)];
  const toolIds = [...new Set(definition.customTools)];
  const servers = Object.entries(definition.mcp ?? {});
  if (!skillIds.length && !toolIds.length && !servers.length) {
    const assembly: AssemblySelection = { skills: [], customTools: [], mcp: [] };
    return { assembly, binding: undefined };
  }

  const directory = join(dirname(root), 'assembly');
  const filename = join(directory, 'assembly.yml');
  const entries = catalog.parse(parse(await readFile(filename, 'utf8')));
  function entry(section: keyof typeof entries, id: string) {
    const items = entries[section];
    if (!items || !Object.hasOwn(items, id)) throw new Error(`${section}.${id} is not registered in assembly.yml`);
    return items[id];
  }
  async function resolveAsset(section: 'skills' | 'customTools', id: string) {
    const entryValue = asset.parse(entry(section, id));
    const path = resolve(directory, typeof entryValue === 'string' ? entryValue : entryValue.path);
    const files = typeof entryValue === 'string' ? [] : entryValue.files ?? [];
    const paths = [...new Set(files.map(file => resolve(dirname(path), file)))].sort();
    const contents = await readFile(path);
    const digest = createHash('sha256').update(contents).digest('hex');
    const dependencies = await Promise.all(paths.map(async file => [
      file, createHash('sha256').update(await readFile(file)).digest('hex'),
    ]));
    return { id, path, contents, binding: { id, path, digest, dependencies } };
  }
  const [skills, customTools, mcp] = await Promise.all([
    Promise.all(skillIds.map(id => resolveAsset('skills', id))),
    Promise.all(toolIds.map(id => resolveAsset('customTools', id))),
    Promise.all(servers.map(async ([id, names]) => {
      const source = sourceConfig.parse(entry('mcp', id));
      const tools = [...new Set(names)];
      if ('from' in source) {
        const native = await loadNativeMcp(id, source, nativeDir);
        return { id, tools, config: { native }, binding: [source, nativeBinding(native)] };
      }
      const config = source.type === 'stdio' ? { ...source, cwd: resolve(directory, source.cwd ?? '.') } : source;
      return { id, tools, config, binding: config };
    })),
  ]);
  const assembly: AssemblySelection = {
    skills: skills.map(({ id, path, contents }) => ({ id, path, text: contents.toString('utf8') })),
    customTools: customTools.map(({ id, path }) => ({ id, path })),
    mcp: mcp.map(({ id, tools, config }) => ({ id, tools, config })),
  };
  return { assembly, binding: {
    skills: skills.map(item => item.binding),
    customTools: customTools.map(item => item.binding),
    mcp: mcp.map(({ id, tools, binding }) => ({ id, tools, binding })),
  } };
}
