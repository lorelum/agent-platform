import { parseErrorResponse } from './api/client';

export async function getSession(): Promise<boolean> {
  const response = await fetch('/v1/auth/session', { cache: 'no-store', credentials: 'same-origin' });
  if (response.status === 401) return false;
  if (response.status !== 204) throw await parseErrorResponse(response);
  return true;
}
export async function logout(): Promise<void> {
  const response = await fetch('/v1/auth/session', {
    method: 'DELETE',
    credentials: 'same-origin',
    cache: 'no-store',
  });
  if (response.status !== 204) throw await parseErrorResponse(response);
}
