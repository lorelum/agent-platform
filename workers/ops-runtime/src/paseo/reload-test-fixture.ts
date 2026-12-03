import type { ActiveRefreshResult, RefreshScope } from './reload.js';

// Stateful local-daemon fixture shared by the two native reload boundary suites.
export function reloadFixture(provider: 'codex' | 'omp') {
  const agents = new Map<string, { id: string; provider: string; cwd: string; labels: Record<string, string>; archivedAt?: string; internal?: boolean; workspaceId?: string }>();
  const reloaded: string[] = [];
  const refreshed: { cwd?: string; providers?: string[] }[] = [];
  let lists = 0;
  const client = {
    async close() {},
    async fetchAgents(options?: { page?: { cursor?: string } }) {
      if (!options?.page?.cursor) lists++;
      const all = [...agents.values()];
      const second = options?.page?.cursor === 'second';
      return { entries: (second ? all.slice(1) : all.slice(0, 2)).map((agent) => ({ agent })), pageInfo: { nextCursor: !second && all.length > 1 ? 'second' : null, hasMore: !second && all.length > 1 } };
    },
    async fetchAgent({ agentId }: { agentId: string }) { const agent = agents.get(agentId); return agent ? { agent } : null; },
    async refreshProvidersSnapshot(options?: { cwd?: string; providers?: string[] }) { refreshed.push(options ?? {}); return { acknowledged: true, requestId: '' }; },
    async listProviderModels() { return { provider, models: provider === 'codex' ? [{ provider, id: 'new-model', label: 'New' }] : [], fetchedAt: '', requestId: '' }; },
    async refreshActiveAgent(id: string, _signal: AbortSignal, _expected?: RefreshScope): Promise<ActiveRefreshResult> {
      reloaded.push(id);
      return 'refreshed';
    },
  };
  return { agents, client, reloaded, refreshed, listCount: () => lists };
}
