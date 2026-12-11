import type { DaemonClient, FetchAgentsOptions } from '@getpaseo/client/internal/daemon-client';

export type Outcome = { status: 'succeeded' | 'failed' | 'unknown' | 'skipped'; reason?: string };
type Agent = { id: string; provider: string; cwd: string; workspaceId?: string; archivedAt?: string | null; internal?: boolean; labels: Record<string, string> };
export type ActiveRefreshResult = 'refreshed' | 'next-start' | 'rejected' | 'unsupported' | 'scope-changed';
export type RefreshScope = { provider: 'codex' | 'omp'; cwd: string; workspaceId: string };
export type ReloadClient = Pick<DaemonClient, 'close' | 'refreshProvidersSnapshot' | 'listProviderModels'> & {
  fetchAgents(options?: FetchAgentsOptions): Promise<{ entries: { agent: Agent }[]; pageInfo: { nextCursor: string | null; hasMore: boolean } }>;
  fetchAgent(options: { agentId: string }): Promise<{ agent: Agent } | null>;
  refreshActiveAgent(agentId: string, signal: AbortSignal, expected?: RefreshScope): Promise<ActiveRefreshResult>;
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
export type SessionReloadClient = ReloadClient & { isReloadConnectionOpen(): boolean };
export type SessionReloadDeps = Omit<NativeReloadDeps, 'connect'> & { connect: () => Promise<SessionReloadClient> };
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

/** Refresh sessions without model catalog visibility confirmation. */
export async function reloadSessions(deps: NativeReloadDeps, provider: 'codex' | 'omp'): Promise<ReloadResult> {
  return reload(deps, provider);
}

/** Own one connection for a serial Skills or MCP operation, with a fresh discovery and budget per provider. */
export async function withSessionReload<T>(deps: SessionReloadDeps, run: (refresh: (provider: 'codex' | 'omp') => Promise<ReloadResult>) => Promise<T>): Promise<T> {
  let connection: SessionReloadClient | undefined;
  const shared = { ...deps, connect: async () => {
    if (connection?.isReloadConnectionOpen()) return connection;
    const disconnected = connection;
    connection = undefined;
    await disconnected?.close();
    connection = await deps.connect();
    return connection;
  } };
  try { return await run((provider) => reload(shared, provider, undefined, undefined, false)); }
  finally {
    try { await connection?.close(); }
    catch { process.stderr.write('[paseo] native reload connection close failed\n'); }
  }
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
  closeClient = true,
): Promise<ReloadResult & { projectionChanged?: boolean }> {
  const result: ReloadResult & { projectionChanged?: boolean } = { discovery: { status: 'skipped' }, directories: [], sessions: [] };
  const deadline = Date.now() + deps.operationWaitMs;
  const call = <T>(op: () => Promise<T>) => bounded(op, Math.min(deps.requestWaitMs, deadline - Date.now()));
  const timing = { connection_ms: 0, discovery_ms: 0, directory_ms: 0, protected_refresh_ms: 0, legacy_readback_ms: 0 };
  const timed = async <T>(stage: keyof typeof timing, op: () => Promise<T>): Promise<T> => {
    const start = performance.now();
    try { return await op(); } finally { timing[stage] += performance.now() - start; }
  };
  let client: ReloadClient | undefined;
  const projectionCurrent = () => { try { return current?.() ?? true; } catch { return false; } };
  try {
    let connected: ReloadClient;
    try { client = connected = await timed('connection_ms', deps.connect); }
    catch { result.discovery = { status: 'failed', reason: 'paseo-connection-failed' }; return result; }
    let initial: Map<string, Agent>;
    try { initial = await timed('discovery_ms', () => targets(connected, provider, call)); result.discovery = { status: 'succeeded' }; }
    catch (error) { result.discovery = failure(error); return result; }
    result.sessions = [...initial.values()].map((a) => ({ agentId: a.id, cwd: a.cwd, status: 'skipped', reason: 'not-attempted' }));
    if (confirmDirectory) for (const cwd of new Set(['/workspace', ...[...initial.values()].map((a) => a.cwd)])) {
      const directory: Outcome & { cwd: string } = { cwd, status: 'unknown' };
      result.directories.push(directory);
      await timed('directory_ms', async () => {
        try {
          const refreshed = await call(() => connected.refreshProvidersSnapshot({ cwd, providers: [provider] }));
          if (!refreshed.acknowledged) { Object.assign(directory, { status: 'failed', reason: 'refresh-rejected' }); return; }
          if (!await confirmDirectory(connected, cwd, call)) Object.assign(directory, { status: 'failed', reason: 'models-not-visible' });
          else directory.status = 'succeeded';
        } catch (error) { Object.assign(directory, failure(error)); }
      });
    }
    let legacyAgents: Map<string, Agent> | undefined;
    const confirmed = new Set(result.directories.filter((d) => d.status === 'succeeded').map((d) => d.cwd));
    for (const session of result.sessions) {
      const original = initial.get(session.agentId)!;
      if (!original.workspaceId) { session.reason = 'scope-changed'; continue; }
      const expected: RefreshScope = { provider, cwd: original.cwd, workspaceId: original.workspaceId };
      if (confirmDirectory && !confirmed.has(session.cwd)) { session.reason = 'directory-unconfirmed'; continue; }
      if (!projectionCurrent()) { result.projectionChanged = true; break; }
      const controller = new AbortController();
      let dispatched = false;
      try {
        dispatched = true;
        let outcome = await timed('protected_refresh_ms', () => call(() => connected.refreshActiveAgent(session.agentId, controller.signal, expected)));
        if (outcome === 'unsupported') {
          // Only a correlated unknown_schema proves that the scoped mutation
          // was never accepted. Retain the legacy directory and point checks.
          dispatched = false;
          try { legacyAgents ??= await timed('legacy_readback_ms', () => targets(connected, provider, call)); }
          catch (error) { result.discovery = failure(error); return result; }
          const known = legacyAgents.get(session.agentId);
          if (!known || known.cwd !== expected.cwd || known.workspaceId !== expected.workspaceId) {
            session.reason = 'scope-changed'; continue;
          }
          const latest = await timed('legacy_readback_ms', () => call(() => connected.fetchAgent({ agentId: session.agentId })));
          if (!latest || latest.agent.id !== session.agentId || !eligible(latest.agent, provider) ||
              latest.agent.cwd !== expected.cwd || latest.agent.workspaceId !== expected.workspaceId) {
            session.reason = 'scope-changed'; continue;
          }
          if (!projectionCurrent()) { result.projectionChanged = true; break; }
          dispatched = true;
          outcome = await timed('protected_refresh_ms', () => call(() => connected.refreshActiveAgent(session.agentId, controller.signal)));
        }
        if (outcome === 'refreshed') {
          session.status = 'succeeded';
          delete session.reason;
        } else if (outcome === 'next-start') {
          session.status = 'skipped';
          session.reason = 'next-start';
        } else if (outcome === 'scope-changed') {
          session.reason = 'scope-changed';
        } else {
          session.status = 'failed';
          session.reason = outcome === 'unsupported' ? 'protected-refresh-unavailable' : 'native-operation-failed';
        }
      } catch (error) { Object.assign(session, failure(error, dispatched)); }
      finally { controller.abort(); }
    }
    if (!projectionCurrent()) result.projectionChanged = true;
    return result;
  } finally {
    try { if (closeClient) await client?.close(); }
    finally {
      const fields = Object.entries(timing).map(([stage, ms]) => `${stage}=${Math.round(ms)}`);
      process.stderr.write(`[paseo] native reload timing provider=${provider} ${fields.join(' ')}\n`);
    }
  }
}
