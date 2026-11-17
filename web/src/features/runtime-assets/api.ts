import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';

export async function getResidentCandidate(): Promise<Schemas['ResidentCombination']> {
  return readJson(await authedFetch('/v1/resident-candidate'));
}

export async function registerResidentCandidate(
  candidate: Schemas['ResidentCandidateRegistration'],
): Promise<Schemas['ResidentCombination']> {
  return readJson(
    await authedFetch('/v1/resident-candidate', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(candidate),
    }),
  );
}
