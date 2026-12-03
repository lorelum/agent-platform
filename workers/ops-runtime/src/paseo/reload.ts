import type { DaemonClient, FetchAgentsOptions } from '@getpaseo/client/internal/daemon-client';

export type Outcome = { status: 'succeeded' | 'failed' | 'unknown' | 'skipped'; reason?: string };
type Agent = { id: string; provider: string; cwd: string; workspaceId?: string; archivedAt?: string | null; internal?: boolean; labels: Record<string, string> };
export type ActiveRefreshResult = 'refreshed' | 'next-start' | 'rejected' | 'unsupported';
export type ReloadClient = Pick<DaemonClient, 'close' | 'refreshProvidersSnapshot' | 'listProviderModels'> & {
  fetchAgents(options?: FetchAgentsOptions): Promise<{ entries: { agent: Agent }[]; pageInfo: { nextCursor: string | null; hasMore: boolean } }>;
  fetchAgent(options: { agentId: string }): Promise<{ agent: Agent } | null>;
  refreshActiveAgent(agentId: string, signal: AbortSignal): Promise<ActiveRefreshResult>;
};
export type ReloadResult = {
  discovery: Outcome;
  directories: (Outcome & { cwd: string })[];
  sessions: (Outcome & { agentId: string; cwd: string })[];
};
export type NativeReloadDeps = {
  connect: () => Promise<ReloadClient>;
  operationWaitMs: number;
  requestWaitMs: number;
};
class Deadline extends Error {}
function eligible(agent: Agent, provider: string): boolean {
  return agent.provider === provider && !agent.archivedAt && !agent.internal &&
    !Object.hasOwn(agent.labels, 'paseo.parent-agent-id');
}
// Timeouts do not cancel accepted native operations; never automatically retry a reload.
async function bounded<T>(operation: () => Promise<T>, ms: number): Promise<T> {
  if (ms <= 0) throw new Deadline();
  let timer: NodeJS.Timeout | undefined;
  try {
    const { promise, reject } = Promise.withResolvers<never>();
    timer = setTimeout(() => reject(new Deadline()), ms);
    return await Promise.race([operation(), promise]);
  } finally { clearTimeout(timer); }
}
function failure(error: unknown, refreshing = false): Outcome {
  if (!refreshing && error instanceof Error && error.name === 'DaemonRpcError') {
    return { status: 'failed', reason: 'native-operation-failed' };
  }
  return { status: 'unknown', reason: error instanceof Deadline ? 'deadline' : 'native-operation-unconfirmed' };
}
async function targets(client: ReloadClient, provider: string, call: <T>(op: () => Promise<T>) => Promise<T>): Promise<Map<string, Agent>> {
  const agents = new Map<string, Agent>();
  const cursors = new Set<string>();
  let cursor: string | undefined;
  do {
    const page = await call(() => client.fetchAgents({
      includeBackground: false, filter: { includeArchived: false, includeBackground: false },
      sort: [{ key: 'created_at', direction: 'desc' }], page: { limit: 200, cursor },
    }));
    for (const { agent } of page.entries) {
      if (eligible(agent, provider)) agents.set(agent.id, agent);
      else agents.delete(agent.id);
    }
    cursor = page.pageInfo.nextCursor ?? undefined;
    if ((page.pageInfo.hasMore && !cursor) || (cursor && cursors.has(cursor))) throw new Error('incomplete directory');
    if (cursor) cursors.add(cursor);
  } while (cursor);
  return agents;
}

/** Operates only on the caller's Worker endpoint; session targets live for this invocation only. */
export async function reloadProvider(
  deps: NativeReloadDeps,
  provider: 'codex' | 'omp',
  confirmDirectory: (client: ReloadClient, cwd: string, call: <T>(op: () => Promise<T>) => Promise<T>) => Promise<boolean>,
  current: () => boolean,
): Promise<ReloadResult & { projectionChanged?: boolean }> {
  return reload(deps, provider, confirmDirectory, current);
}

/** Skills need native reload, not model catalog visibility confirmation. */
export async function reloadSessions(deps: NativeReloadDeps, provider: 'codex' | 'omp'): Promise<ReloadResult> {
  return reload(deps, provider);
}

export type ReloadStatus = 'completed' | 'partial' | 'unknown';
export function summarizeReload(result: ReloadResult): ReloadStatus {
  let status: ReloadStatus = 'completed';
  const include = (outcome: Outcome) => {
    if (outcome.status === 'failed') status = 'partial';
    else if (outcome.status !== 'succeeded' && status !== 'partial') status = 'unknown';
  };
  include(result.discovery);
  for (const outcome of result.directories) include(outcome);
  for (const outcome of result.sessions) {
    if (outcome.status === 'skipped' && outcome.reason === 'next-start') continue;
    include(outcome);
  }
  return status;
}

async function reload(
  deps: NativeReloadDeps,
  provider: 'codex' | 'omp',
  confirmDirectory?: (client: ReloadClient, cwd: string, call: <T>(op: () => Promise<T>) => Promise<T>) => Promise<boolean>,
  current?: () => boolean,
): Promise<ReloadResult & { projectionChanged?: boolean }> {
  const result: ReloadResult & { projectionChanged?: boolean } = { discovery: { status: 'skipped' }, directories: [], sessions: [] };
  const deadline = Date.now() + deps.operationWaitMs;
  const call = <T>(op: () => Promise<T>) => bounded(op, Math.min(deps.requestWaitMs, deadline - Date.now()));
  let client: ReloadClient;
  try { client = await deps.connect(); }
  catch { result.discovery = { status: 'failed', reason: 'paseo-connection-failed' }; return result; }
  const projectionCurrent = () => { try { return current?.() ?? true; } catch { return false; } };
  try {
    let initial: Map<string, Agent>;
    try { initial = await targets(client, provider, call); result.discovery = { status: 'succeeded' }; }
    catch (error) { result.discovery = failure(error); return result; }
    result.sessions = [...initial.values()].map((a) => ({ agentId: a.id, cwd: a.cwd, status: 'skipped', reason: 'not-attempted' }));
    if (confirmDirectory) for (const cwd of new Set(['/workspace', ...[...initial.values()].map((a) => a.cwd)])) {
      const directory: Outcome & { cwd: string } = { cwd, status: 'unknown' };
      result.directories.push(directory);
      try {
        const refreshed = await call(() => client.refreshProvidersSnapshot({ cwd, providers: [provider] }));
        if (!refreshed.acknowledged) { Object.assign(directory, { status: 'failed', reason: 'refresh-rejected' }); continue; }
        if (!await confirmDirectory(client, cwd, call)) Object.assign(directory, { status: 'failed', reason: 'models-not-visible' });
        else directory.status = 'succeeded';
      } catch (error) { Object.assign(directory, failure(error)); }
    }
    let currentAgents: Map<string, Agent>;
    try { currentAgents = await targets(client, provider, call); }
    catch (error) { result.discovery = failure(error); return result; }
    const confirmed = new Set(result.directories.filter((d) => d.status === 'succeeded').map((d) => d.cwd));
    for (const session of result.sessions) {
      const original = initial.get(session.agentId)!;
      const known = currentAgents.get(session.agentId);
      if (!known || known.cwd !== original.cwd || known.workspaceId !== original.workspaceId) { session.reason = 'scope-changed'; continue; }
      if (confirmDirectory && !confirmed.has(session.cwd)) { session.reason = 'directory-unconfirmed'; continue; }
      let refresh: AbortController | undefined;
      try {
        const latest = await call(() => client.fetchAgent({ agentId: session.agentId }));
        if (!latest || !eligible(latest.agent, provider) || latest.agent.cwd !== original.cwd || latest.agent.workspaceId !== original.workspaceId) {
          session.reason = 'scope-changed'; continue;
        }
        if (!projectionCurrent()) { result.projectionChanged = true; break; }
        // After dispatch the old runtime may have closed, even if the RPC returned an error.
        const controller = new AbortController();
        refresh = controller;
        const outcome = await call(() => client.refreshActiveAgent(session.agentId, controller.signal));
        if (outcome === 'refreshed') {
          session.status = 'succeeded';
          delete session.reason;
        } else if (outcome === 'next-start') {
          session.status = 'skipped';
          session.reason = 'next-start';
        } else {
          session.status = 'failed';
          session.reason = outcome === 'unsupported' ? 'protected-refresh-unavailable' : 'native-operation-failed';
        }
      } catch (error) { Object.assign(session, failure(error, refresh !== undefined)); }
      finally { refresh?.abort(); }
    }
    if (!projectionCurrent()) result.projectionChanged = true;
    return result;
  } finally { await client.close(); }
}
