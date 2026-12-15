import { queryOptions } from '@tanstack/react-query';
import type { Schemas } from './client';
import { authedFetch, readJson, withNetworkGuard } from './client';
import { queryKeys } from './queryKeys';

export async function listContainers(
  filters: {
    pageToken?: string;
    pageSize?: number;
    q?: string;
    status?: string;
    agent?: string;
  } = {},
): Promise<Schemas['ContainerList']> {
  const query = new URLSearchParams();
  if (filters.pageToken) query.set('page_token', filters.pageToken);
  if (filters.pageSize !== undefined) query.set('page_size', String(filters.pageSize));
  if (filters.q?.trim()) query.set('q', filters.q.trim());
  if (filters.status) query.set('status', filters.status);
  if (filters.agent) query.set('agent', filters.agent);
  const res = await authedFetch(`/v1/containers${query.size > 0 ? `?${query}` : ''}`);
  return readJson(res);
}

/** 读取全部容器页。调用方只需要展示选择器时使用，避免静默漏掉后续页。 */
async function listAllContainers(): Promise<Schemas['ContainerSummary'][]> {
  const items: Schemas['ContainerSummary'][] = [];
  let pageToken: string | undefined;
  do {
    const page = await listContainers({ pageToken, pageSize: 100 });
    items.push(...page.items);
    pageToken = page.next_page_token || undefined;
  } while (pageToken !== undefined);
  return items;
}

export const injectionTargets = queryOptions({
  queryKey: queryKeys.environments.injectionTargets(),
  queryFn: () => withNetworkGuard(listAllContainers),
});

export async function getContainer(id: string): Promise<Schemas['ContainerDetail']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}`);
  return readJson(res);
}
