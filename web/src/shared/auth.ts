import type { Schemas } from '../api/client';
import { parseErrorResponse, readJson } from '../api/client';

export type Account = Schemas['Account'];
export async function getSession(): Promise<Account | null> {
  const response = await fetch('/v1/auth/session', { cache: 'no-store', credentials: 'same-origin' });
  if (response.status === 401) return null;
  return readJson<Account>(response);
}
export async function logout(): Promise<void> {
  const response = await fetch('/v1/auth/session', {
    method: 'DELETE', credentials: 'same-origin', cache: 'no-store',
  });
  if (response.status !== 204) throw await parseErrorResponse(response);
}
export async function login(username: string, password: string): Promise<Account> {
  const response = await fetch('/v1/auth/login', {
    cache: 'no-store', credentials: 'same-origin', method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username, password } satisfies Schemas['LoginRequest']),
  });
  return readJson<Account>(response);
}
