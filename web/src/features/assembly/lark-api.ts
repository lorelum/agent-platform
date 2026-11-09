import { authedFetch, expectNoContent, readJson, type Schemas } from '../../api/client';

export async function listLarkConfigs(): Promise<{ items: Schemas['LarkConfig'][]; version: string }> {
  return readJson(await authedFetch('/v1/lark-configs'));
}
export async function saveLarkConfig(id: string | undefined, request: Schemas['LarkConfigWrite']): Promise<Schemas['LarkConfig']> {
  return readJson(await authedFetch(id ? `/v1/lark-configs/${encodeURIComponent(id)}` : '/v1/lark-configs', {
    method: id ? 'PUT' : 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(request),
  }));
}
export async function deleteLarkConfig(id: string): Promise<void> {
  await expectNoContent(await authedFetch(`/v1/lark-configs/${encodeURIComponent(id)}`, { method: 'DELETE' }));
}
export async function getWorkerLark(id: string): Promise<Schemas['LarkState']> {
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/lark`));
}
export async function selectWorkerLark(id: string, configId: string, revision: number, maintenance: boolean): Promise<unknown> {
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/lark`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ configId, revision, maintenance }) }));
}
export async function checkWorkerLark(id: string, identity: 'bot' | 'user'): Promise<Schemas['LarkState']> {
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/lark/check`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ identity }) }));
}
export async function logoutWorkerLark(id: string): Promise<Schemas['LarkState']> {
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/lark/logout`, { method: 'POST' }));
}
export async function larkAuthorization(worker: string, id: string, method: 'GET' | 'PUT' | 'DELETE', scopes?: string[]): Promise<Schemas['LarkAuthorization']> {
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(worker)}/lark/authorizations/${id}`, {
    method, ...(method === 'PUT' ? { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ scopes }) } : {}),
  }));
}
