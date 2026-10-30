import type { Schemas } from '../../../api/client';
import { authedFetch, readJson } from '../../../api/client';

export async function listInstructions(): Promise<{ items: Schemas['Instruction'][] }> {
  return readJson(await authedFetch('/v1/instructions'));
}
