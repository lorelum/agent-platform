import { createHash } from 'node:crypto';
import { readdir, readFile } from 'node:fs/promises';
import { join, resolve } from 'node:path';
import { parse } from 'yaml';
import { agentDefinition, definitionRef, type AgentDefinition } from '../shared/agent-definition.ts';
import type { DefinitionList } from '../shared/definitions.ts';
import { resolveAssembly, type AssemblySelection, type AssetFingerprints } from './assembly-config.ts';

export interface LoadedDefinition {
  definition: AgentDefinition;
  fingerprint: string;
  assets: AssetFingerprints;
  unavailable: string[];
  instructions: string;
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

export async function loadDefinition(root: string, configId: string, revision: number, nativeDir: string,
  saved?: { fingerprint: string; assets?: AssetFingerprints }): Promise<LoadedDefinition> {
  const directory = join(root, configId, String(revision));
  const definition = await readManifest(directory, configId, revision).catch(error => {
    if (error?.code === 'ENOENT') throw new Error(`Definition ${configId}@${revision} is unavailable`, { cause: error });
    throw error;
  });
  const instructions = await readFile(resolve(directory, definition.instructions), 'utf8');
  const base = createHash('sha256').update(JSON.stringify([definition, instructions, []]));
  const fingerprint = base.copy().digest('hex');
  const mismatch = `Definition ${configId}@${revision} differs from the saved session`;
  if (saved?.assets && fingerprint !== saved.fingerprint) throw new Error(mismatch);
  const { assembly, fingerprints, unavailable, legacyBinding } = await resolveAssembly(root, definition, nativeDir, saved?.assets);
  if (saved && !saved.assets) {
    // Old sessions stored one opaque digest. Upgrade only after verifying it in full.
    if (legacyBinding) base.update(JSON.stringify(legacyBinding));
    if (unavailable.length || base.digest('hex') !== saved.fingerprint) throw new Error(mismatch);
  }
  return { definition, fingerprint, assets: saved?.assets ?? fingerprints, unavailable, instructions, assembly };
}

export async function listDefinitionsOnHost(root: string): Promise<DefinitionList> {
  const definitions: DefinitionList['definitions'] = [];
  const unavailable: DefinitionList['unavailable'] = [];
  const entries = await readdir(root, { withFileTypes: true }).catch(error => {
    if (error?.code === 'ENOENT') return [];
    throw error;
  });
  for (const id of entries) {
    if (!id.isDirectory() || !definitionRef.shape.configId.safeParse(id.name).success) continue;
    for (const dir of await readdir(join(root, id.name), { withFileTypes: true })) {
      const revision = Number(dir.name);
      if (!dir.isDirectory() || !Number.isSafeInteger(revision) || revision < 1 || String(revision) !== dir.name) continue;
      try {
        const definition = await readManifest(join(root, id.name, dir.name), id.name, revision);
        definitions.push({ configId: id.name, revision, name: definition.name, model: definition.model });
      } catch (error) {
        const message = error instanceof Error ? error.message : String(error);
        unavailable.push({ configId: id.name, revision, message });
      }
    }
  }
  definitions.sort((a, b) => a.name.localeCompare(b.name) || b.revision - a.revision);
  return { definitions, unavailable };
}
