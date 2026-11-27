import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { dirname, join, relative, resolve, sep } from 'node:path';
import { parse } from 'yaml';
import { z } from 'zod';
import type { AgentDefinition } from '../shared/agent-definition.ts';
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
  skills: z.unknown().optional(),
  mcp: z.unknown().optional(),
  customTools: z.unknown().optional(),
});

export interface AssemblySelection {
  skills: { id: string; path: string; text: string }[];
  customTools: { id: string; path: string }[];
  mcp: { id: string; config: z.infer<typeof mcpServer> | { native: NativeMcpConfig }; tools: string[] }[];
}

export type AssetFingerprints = Record<string, string>;

export async function resolveAssembly(root: string, definition: AgentDefinition, nativeDir: string,
  expected?: AssetFingerprints) {
  const skills = [...new Set(definition.skills)];
  const customTools = [...new Set(definition.customTools)];
  const servers = Object.entries(definition.mcp ?? {});
  const fingerprints: AssetFingerprints = {};
  const unavailable: string[] = [];
  const assembly: AssemblySelection = { skills: [], customTools: [], mcp: [] };
  if (!skills.length && !customTools.length && !servers.length) {
    return { assembly, fingerprints, unavailable, legacyBinding: undefined };
  }

  const directory = join(dirname(root), 'assembly');
  const entries = await readFile(join(directory, 'assembly.yml'), 'utf8')
    .then(text => catalog.parse(parse(text))).catch(() => undefined);
  function entry(section: keyof NonNullable<typeof entries>, id: string) {
    const items = z.record(z.string(), z.unknown()).parse(entries?.[section] ?? {});
    return Object.hasOwn(items, id) ? items[id] : undefined;
  }
  const digest = (content: string | Buffer) => createHash('sha256').update(content).digest('hex');
  async function resolveAsset(section: 'skills' | 'customTools', id: string) {
    const configured = asset.parse(entry(section, id));
    const path = resolve(directory, typeof configured === 'string' ? configured : configured.path);
    const files = typeof configured === 'string' ? [] : configured.files ?? [];
    const base = dirname(path);
    const paths = [...new Set(files.map(file => resolve(base, file)))].sort();
    const contents = await readFile(path);
    const dependencies = await Promise.all(paths.map(async file => [file, digest(await readFile(file))] as const));
    const entryDigest = digest(contents);
    const portableDependencies = dependencies.map(([file, fingerprint]) =>
      [relative(base, file).split(sep).join('/'), fingerprint]).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0);
    return { item: { id, path, text: contents.toString('utf8') }, identity: [entryDigest, portableDependencies],
      legacy: { id, path, digest: entryDigest, dependencies } };
  }
  async function select<T, L>(label: string, read: () => Promise<{ item: T; identity: unknown; legacy: L }>) {
    if (expected && !Object.hasOwn(expected, label)) {
      unavailable.push(`${label}：会话创建时未绑定此资产`);
      return undefined;
    }
    try {
      const result = await read();
      const actual = digest(JSON.stringify(result.identity));
      if (expected && actual !== expected[label]) {
        unavailable.push(`${label}：与会话绑定的资产不一致`);
        return undefined;
      }
      fingerprints[label] = actual;
      return result;
    } catch {
      unavailable.push(`${label}：登记或资产不可读取`);
      return undefined;
    }
  }
  const [selectedSkills, selectedTools, selectedServers] = await Promise.all([
    Promise.all(skills.map(id => select(`Skill ${id}`, () => resolveAsset('skills', id)))),
    Promise.all(customTools.map(id => select(`工具 ${id}`, () => resolveAsset('customTools', id)))),
    Promise.all(servers.map(([id, names]) => select(`MCP ${id}`, async () => {
      const source = sourceConfig.parse(entry('mcp', id));
      const tools = [...new Set(names)];
      let config: AssemblySelection['mcp'][number]['config'];
      let binding: unknown;
      if ('from' in source) {
        const native = await loadNativeMcp(id, source, nativeDir);
        config = { native };
        binding = [source, nativeBinding(native)];
      } else {
        if (process.env.AP_OMP_PROJECTED_MCP) throw new Error('Worker MCP requires an accepted projection');
        config = source.type === 'stdio' ? { ...source, cwd: resolve(directory, source.cwd ?? '.') } : source;
        binding = config;
      }
      return { item: { id, tools, config }, identity: binding, legacy: { id, tools, binding } };
    }))),
  ]);
  const availableSkills = selectedSkills.filter(item => item !== undefined);
  const availableTools = selectedTools.filter(item => item !== undefined);
  const availableServers = selectedServers.filter(item => item !== undefined);
  assembly.skills = availableSkills.map(({ item }) => item);
  assembly.customTools = availableTools.map(({ item: { id, path } }) => ({ id, path }));
  assembly.mcp = availableServers.map(({ item }) => item);
  const legacyBinding = unavailable.length ? undefined : {
    skills: availableSkills.map(({ legacy }) => legacy),
    customTools: availableTools.map(({ legacy }) => legacy),
    mcp: availableServers.map(({ legacy }) => legacy),
  };
  return { assembly, fingerprints, unavailable: unavailable.sort(), legacyBinding };
}
