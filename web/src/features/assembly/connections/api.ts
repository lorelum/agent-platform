import type { Schemas } from '../../../api/client';
import { authedFetch, expectNoContent, readJson } from '../../../api/client';

export async function listGitHubConfigs(): Promise<Schemas['GitHubConfigList']> {
  return readJson(await authedFetch('/v1/github-configs'));
}

export async function createGitHubConfig(name: string, pat: string): Promise<Schemas['GitHubConfig']> {
  return readJson(await authedFetch('/v1/github-configs', {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, pat }),
  }));
}

export async function checkGitHubConfig(id: string): Promise<Schemas['GitHubConfig']> {
  return readJson(await authedFetch(`/v1/github-configs/${encodeURIComponent(id)}/check`, { method: 'POST' }));
}

export async function rotateGitHubPAT(id: string, pat: string): Promise<Schemas['GitHubConfig']> {
  return readJson(await authedFetch(`/v1/github-configs/${encodeURIComponent(id)}/rotate`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ pat }),
  }));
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
