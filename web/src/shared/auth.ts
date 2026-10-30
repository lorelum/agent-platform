import type { Schemas } from '../api/client';
import { parseErrorResponse } from '../api/client';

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

/** 校验管理员 token。成功 204 无 body（不得调 json()）；失败 401/400。 */
export async function login(token: string): Promise<void> {
  const res = await fetch('/v1/auth/login', {
    cache: 'no-store',
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token } satisfies Schemas['LoginRequest']),
  });
  if (res.status === 204) return;
  throw await parseErrorResponse(res);
}
