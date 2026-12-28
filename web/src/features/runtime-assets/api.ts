import type { Schemas } from '@/api/client';
import { ApiError, apiGet, apiSend } from '@/api/client';

export type ResidentAgent = Schemas['ResidentAgent'];

export async function listResidentAgents(): Promise<ResidentAgent[]> {
  const res = await apiGet<Schemas['ResidentAgentList']>('/v1/resident-agents');
  return res.items;
}

export async function getResidentCandidate(): Promise<Schemas['ResidentCombination']> {
  return apiGet<Schemas['ResidentCombination']>('/v1/resident-candidate');
}

export async function getResidentCandidateOptional(): Promise<Schemas['ResidentCombination'] | null> {
  try {
    return await getResidentCandidate();
  } catch (error) {
    if (error instanceof ApiError && error.status === 422 && error.code === 'MODEL_UNAVAILABLE') return null;
    throw error;
  }
}

export async function registerResidentCandidate(
  candidate: Schemas['ResidentCombination'],
): Promise<Schemas['ResidentCombination']> {
  return apiSend<Schemas['ResidentCombination']>('/v1/resident-candidate', 'PUT', candidate);
}
