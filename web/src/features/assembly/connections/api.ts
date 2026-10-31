import type { Schemas } from '../../../api/client';
import { authedFetch, expectNoContent, readJson } from '../../../api/client';

export async function listGitHubConfigs(): Promise<Schemas['GitHubConfigList']> {
  return readJson(await authedFetch('/v1/github-configs'));
}

export async function startGitHubAuthorization(id: string, request: { name: string } | { configId: string }): Promise<Schemas['GitHubAuthorization']> {
  return readJson(await authedFetch(`/v1/github-authorizations/${encodeURIComponent(id)}`, {
    method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(request),
  }));
}

export async function getGitHubAuthorization(id: string): Promise<Schemas['GitHubAuthorization']> {
  return readJson(await authedFetch(`/v1/github-authorizations/${encodeURIComponent(id)}`));
}

export async function cancelGitHubAuthorization(id: string): Promise<Schemas['GitHubAuthorization']> {
  return readJson(await authedFetch(`/v1/github-authorizations/${encodeURIComponent(id)}`, { method: 'DELETE' }));
}

export async function checkGitHubConfig(id: string): Promise<Schemas['GitHubConfig']> {
  return readJson(await authedFetch(`/v1/github-configs/${encodeURIComponent(id)}/check`, { method: 'POST' }));
}


export async function deleteGitHubConfig(id: string): Promise<void> {
  await expectNoContent(await authedFetch(`/v1/github-configs/${encodeURIComponent(id)}`, { method: 'DELETE' }));
}

export async function getWorkerGitHubConfig(id: string): Promise<Schemas['WorkerGitHubConfig']> {
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/github-config`));
}

export async function selectWorkerGitHubConfig(id: string, configId: string, revision: number): Promise<Schemas['WorkerGitHubConfig']> {
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/github-config`, {
    method: 'PUT', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ configId, revision, maintenance: true }),
  }));
}
