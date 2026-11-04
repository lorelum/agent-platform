import { authedFetch, readJson } from '../../api/client';
import type { Schemas } from '../../api/client';

export type Agent = 'codex' | 'omp';
export type NativePluginRequest = Schemas['NativePluginRequest'];
export type NativePluginResult = Schemas['NativePluginResult'];
export type NativePluginInventory = Schemas['NativePluginInventory'];
export type NativeHookReview = Schemas['NativeHookReview'];

function endpoint(worker: string, agent: Agent) {
  return `/v1/containers/${encodeURIComponent(worker)}/plugins/${agent}`;
}
export async function listNativePlugins(worker: string, agent: Agent): Promise<NativePluginInventory> {
  return readJson(await authedFetch(endpoint(worker, agent)));
}
export async function applyNativePlugin(worker: string, agent: Agent, request: NativePluginRequest): Promise<NativePluginResult> {
  return readJson(await authedFetch(endpoint(worker, agent), { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(request) }));
}
export async function reviewNativeHook(worker: string, agent: Agent, key: string, currentHash: string): Promise<NativeHookReview> {
  return readJson(await authedFetch(`${endpoint(worker, agent)}/review`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ key, currentHash }) }));
}
