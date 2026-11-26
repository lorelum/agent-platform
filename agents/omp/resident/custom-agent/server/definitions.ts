import { createHash } from 'node:crypto';
import { readdir, readFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { parse } from 'yaml';
import { agentDefinition, definitionRef, type AgentDefinition, type DefinitionSummary } from '../shared/agent-definition.ts';
import { resolveAssembly, type AssemblySelection } from './assembly-config.ts';

export interface LoadedDefinition {
  definition: AgentDefinition;
  fingerprint: string;
  instructions: string;
  skills: { path: string; text: string }[];
  assembly: AssemblySelection;
}

async function readManifest(directory: string, configId: string, revision: number) {
  const manifest = await readFile(join(directory, 'agent.yml'), 'utf8').catch(error => {
    if (error?.code !== 'ENOENT') throw error;
    return readFile(join(directory, 'agent.yaml'), 'utf8');
  });
  const definition = agentDefinition.parse(parse(manifest));
  if (definition.id !== configId || definition.revision !== revision) {
    throw new Error(`Definition ${configId}@${revision} does not match its directory`);
  }
  return definition;
}

export async function loadDefinition(root: string, configId: string, revision: number): Promise<LoadedDefinition> {
  const directory = join(root, configId, String(revision));
  const definition = await readManifest(directory, configId, revision);
  const instructions = await readFile(resolve(directory, definition.instructions), 'utf8');
  const skills = await Promise.all(definition.skills.map(async (file) => {
    const path = resolve(directory, file);
    return { path, text: await readFile(path, 'utf8') };
  }));
  const assembly = await resolveAssembly(root, definition);
  const hash = createHash('sha256').update(JSON.stringify([definition, instructions, skills.map(skill => skill.text)]));
  if (assembly.customTools.length || assembly.mcp.length) hash.update(JSON.stringify(assembly));
  const fingerprint = hash.digest('hex');
  return { definition, fingerprint, instructions, skills, assembly };
}

export async function listDefinitionsOnHost(root: string): Promise<DefinitionSummary[]> {
  const definitions: DefinitionSummary[] = [];
  const entries = await readdir(root, { withFileTypes: true }).catch(error => {
    if (error?.code === 'ENOENT') return [];
    throw error;
  });
  for (const id of entries) {
    if (!id.isDirectory() || !definitionRef.shape.configId.safeParse(id.name).success) continue;
    for (const dir of await readdir(join(root, id.name), { withFileTypes: true })) {
      const revision = Number(dir.name);
      if (!dir.isDirectory() || !Number.isSafeInteger(revision) || revision < 1 || String(revision) !== dir.name) continue;
      const definition = await readManifest(join(root, id.name, dir.name), id.name, revision);
      definitions.push({ configId: id.name, revision, name: definition.name, model: definition.model });
    }
  }
  return definitions.sort((a, b) => a.name.localeCompare(b.name) || b.revision - a.revision);
}
