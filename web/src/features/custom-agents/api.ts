import { queryOptions, useMutation, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, expectNoContent, readJson, withNetworkGuard } from '../../api/client';

export type Profile = Schemas['CustomAgentProfile'];
export type Assignment = Schemas['CustomAgentAssignment'];
export type Catalog = Schemas['CustomAgentCatalog'];
export type Runtime = Schemas['CustomAgentRuntime'];
type SourceFilter = 'all' | 'official';
export const sourceLabel = { official: '官方预设', mine: '我的配置', legacy: '旧版配置' };
export const revisionLabel = (p: Pick<Profile, 'revision' | 'availableVersion'>) => p.revision > 0 ? `r${p.revision}` : `尚未采用${p.availableVersion ? ` · ${p.availableVersion}` : ''}`;
// This reserved ID is protected even for an account's pre-profile legacy collision.
export const canDeleteProfile = (p: Pick<Profile, 'id' | 'source'>) => p.source !== 'official' && p.id !== 'ap-daily-report';
export const profileRoute = (id: string) => `/custom-agents/p/${encodeURIComponent(id)}`;
export const workerRoute = (id: string) => `/environments/${encodeURIComponent(id)}?tab=agents`;
export function dailyTime(cron: string) {
  const match = /^(\d{1,2}) (\d{1,2}) \* \* \*$/.exec(cron);
  return match && Number(match[1]) < 60 && Number(match[2]) < 24 ? `${match[2].padStart(2, '0')}:${match[1].padStart(2, '0')}` : '';
}
export function scheduleLabel(cron: string) {
  const time = dailyTime(cron);
  return time ? `每天 ${time}` : cron;
}
const profiles = '/v1/custom-agent-profiles';
const profile = (id: string) => `${profiles}/${encodeURIComponent(id)}`;
const container = (id: string) => `/v1/containers/${encodeURIComponent(id)}`;
const runtime = (id: string) => `${container(id)}/custom-agent-runtime`;

function query<T>(path: string, group = 'custom-agents') {
  return queryOptions({ queryKey: [group, path], queryFn: ({ signal }) => withNetworkGuard(async () =>
    readJson<T>(await authedFetch(path, { signal, scope: 'owned' }))) });
}
export const profileList = (source: SourceFilter = 'all') => query<Schemas['CustomAgentProfileSummary'][]>(`${profiles}?source=${source}`);
export const profileDetail = (id: string) => query<Profile>(profile(id));
export const versions = (id: string) => query<Profile[]>(`${profile(id)}/versions`);
export const profileWorkers = (id: string) => query<Assignment[]>(`${profile(id)}/workers`);
export const profileDeletionImpact = (id: string) => query<Schemas['CustomAgentProfileDeletionImpact']>(`${profile(id)}/deletion-impact`);
export const workerProfiles = (id: string) => query<Assignment[]>(`${container(id)}/custom-agent-profiles`);
export const workerRuntime = (id: string) => query<Runtime>(runtime(id), 'custom-runtime');
export const catalog = (workerId?: string) => query<Catalog>(workerId ? `${runtime(workerId)}/capabilities` : '/v1/custom-agent-runtime/catalog', 'custom-runtime');

function save<T>(path: string, body: unknown) {
  return withNetworkGuard(async () => readJson<T>(await authedFetch(path, { scope: 'owned', method: 'POST',
    headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })));
}
export const createProfile = (body: Schemas['CustomAgentProfileInput']) => save<Profile>(profiles, body);
export const publishVersion = (id: string, body: Schemas['CustomAgentProfileUpdate']) => save<Profile>(`${profile(id)}/versions`, body);
export const adoptVersion = (id: string, body: Schemas['CustomAgentProfileAdoption']) => save<Profile>(`${profile(id)}/adopt`, body);
export const deleteProfile = (id: string, revision: number) => withNetworkGuard(async () =>
  expectNoContent(await authedFetch(`${profile(id)}?baseRevision=${revision}`, { scope: 'owned', method: 'DELETE' })));

export function useAssignment() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({ workerId, profileId, add }: { workerId: string; profileId: string; add: boolean }) => withNetworkGuard(async () =>
      expectNoContent(await authedFetch(`${container(workerId)}/custom-agent-profiles/${encodeURIComponent(profileId)}`, { method: add ? 'PUT' : 'DELETE', scope: 'owned' }))),
    onSuccess: () => client.invalidateQueries({ queryKey: ['custom-agents'] }),
  });
}
