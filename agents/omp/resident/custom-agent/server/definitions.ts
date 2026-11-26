import { createHash } from 'node:crypto';
import { readdir, readFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { parse } from 'yaml';
import { agentDefinition, definitionRef, type AgentDefinition, type DefinitionSummary } from '../shared/agent-definition.ts';

export interface LoadedDefinition {
  definition: AgentDefinition;
  fingerprint: string;
  instructions: string;
  skills: { path: string; text: string }[];
}

export async function loadDefinition(root: string, configId: string, revision: number): Promise<LoadedDefinition> {
  const directory = join(root, configId, String(revision));
  const definition = agentDefinition.parse(parse(await readFile(join(directory, 'agent.yaml'), 'utf8')));
  if (definition.id !== configId || definition.revision !== revision) {
    throw new Error(`Definition ${configId}@${revision} does not match its directory`);
  }
  const instructions = await readFile(resolve(directory, definition.instructions), 'utf8');
  const skills = await Promise.all(definition.skills.map(async (file) => {
    const path = resolve(directory, file);
    return { path, text: await readFile(path, 'utf8') };
  }));
  const fingerprint = createHash('sha256').update(JSON.stringify([definition, instructions, skills.map(skill => skill.text)])).digest('hex');
  return { definition, fingerprint, instructions, skills };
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
      const { definition } = await loadDefinition(root, id.name, revision);
      definitions.push({ configId: id.name, revision, name: definition.name, model: definition.model });
    }
  }
  return definitions.sort((a, b) => a.name.localeCompare(b.name) || b.revision - a.revision);
}
