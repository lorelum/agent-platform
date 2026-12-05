import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';

export async function listInstructions(): Promise<{ items: Schemas['Instruction'][] }> {
  return readJson(await authedFetch('/v1/instructions'));
}

export async function snapshotInitialInstruction(id: string): Promise<NonNullable<Schemas['CreateContainerRequest']['instructions']>[number]> {
  const { configId, confirmation } = await readJson<Schemas['InstructionPreview']>(await authedFetch(`/v1/instructions/${encodeURIComponent(id)}/preview`, { method: 'POST' }));
  return { configId, confirmation };
}
