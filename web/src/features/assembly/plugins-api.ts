import { authedFetch, expectNoContent, readJson } from '../../api/client';
import type { Schemas } from '../../api/client';

export type Agent = 'codex' | 'omp';
export type NativePluginRequest = Schemas['NativePluginRequest'];
export type NativePluginResult = Schemas['NativePluginResult'];
export type NativePluginInventory = Schemas['NativePluginInventory'];
export type NativeHookReview = Schemas['NativeHookReview'];
export type PluginSource = Schemas['PluginSource'];
export type PluginEntry = Schemas['PluginEntry'];

export async function listPluginSources(agent: Agent): Promise<{ items: PluginSource[] }> {
  return readJson(await authedFetch(`/v1/plugin-sources?agent=${agent}`));
}
export async function addPluginSource(agent: Agent, url: string): Promise<PluginSource> {
  return readJson(await authedFetch('/v1/plugin-sources', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent, url }) }));
}
export async function deletePluginSource(source: PluginSource, plugin?: PluginEntry): Promise<void> {
  await expectNoContent(await authedFetch(`/v1/plugin-sources/${encodeURIComponent(source.id)}${plugin ? `/plugins/${encodeURIComponent(plugin.name)}` : ''}?revision=${source.revision}`, { method: 'DELETE' }));
}
export async function installLibraryPlugin(worker: string, source: PluginSource, plugin: PluginEntry): Promise<NativePluginResult> {
  return readJson(await authedFetch(`${endpoint(worker, source.agent)}/install`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ sourceId: source.id, plugin: plugin.name, confirmed: true }) }));
}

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
