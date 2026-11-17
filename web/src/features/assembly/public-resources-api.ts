import { authedFetch, readJson, type Schemas } from '../../api/client';

export type PublicVersion = Schemas['PublicVersion'];
export type PublicVersionSummary = Schemas['PublicVersionSummary'];
export type PublicKind = PublicVersion['kind'];
export const publicLabels: Record<PublicKind, string> = {
  mcp: 'MCP',
  plugin: 'Plugin',
  skill: 'Skill',
  instruction: '用户指令',
};
export const privateResourcePaths: Record<PublicKind, string> = {
  mcp: '/mcp',
  plugin: '/plugins',
  skill: '/skills?tab=content',
  instruction: '/instructions',
};
export const listPublicVersions = async (kind?: PublicKind) =>
  readJson<Schemas['PublicVersionList']>(await authedFetch(`/v1/public-resources${kind ? `?kind=${kind}` : ''}`));
export const getPublicVersion = async (id: string) =>
  readJson<PublicVersion>(await authedFetch(`/v1/public-resources/${encodeURIComponent(id)}`));
export const acceptedPublicResources = async (worker: string) =>
  readJson<{ items: Schemas['PublicUse'][] }>(
    await authedFetch(`/v1/containers/${encodeURIComponent(worker)}/public-resources`),
  );
export async function previewPublicVersion(worker: string, id: string, request: Schemas['PublicApplyRequest']) {
  return readJson<Schemas['PublicApplyPreview']>(
    await authedFetch(
      `/v1/containers/${encodeURIComponent(worker)}/public-resources/${encodeURIComponent(id)}/preview`,
      { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(request) },
    ),
  );
}
export async function applyPublicVersion(worker: string, id: string, request: Schemas['PublicApplyRequest']) {
  return readJson<Schemas['PublicApplyResult']>(
    await authedFetch(`/v1/containers/${encodeURIComponent(worker)}/public-resources/${encodeURIComponent(id)}/apply`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(request),
    }),
  );
}
