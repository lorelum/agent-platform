import { createHash } from 'node:crypto';
import type { DaemonClient, FetchAgentsOptions } from '@getpaseo/client/internal/daemon-client';
import type { IpcServer } from '../../ipc/index.js';

type Agent = { id: string; provider: string; cwd: string; workspaceId?: string; archivedAt?: string | null; internal?: boolean; labels: Record<string, string> };
type CatalogClient = Pick<DaemonClient, 'close' | 'refreshProvidersSnapshot' | 'listProviderModels' | 'refreshAgent'> & {
  fetchAgents(options?: FetchAgentsOptions): Promise<{ entries: { agent: Agent }[]; pageInfo: { nextCursor: string | null; hasMore: boolean } }>;
  fetchAgent(options: { agentId: string }): Promise<{ agent: Agent } | null>;
};
export type ReloadCatalogDeps = {
  readCatalog: () => Buffer;
  connect: () => Promise<CatalogClient>;
  sleep: (ms: number) => Promise<void>;
  hashWaitMs: number;
  operationWaitMs: number;
  requestWaitMs: number;
  pollIntervalMs: number;
};
type Outcome = { status: 'succeeded' | 'failed' | 'unknown' | 'skipped'; reason?: string };
export type CatalogActivation = {
  catalogSHA256: string;
  file: Outcome;
  discovery: Outcome;
  directories: (Outcome & { cwd: string })[];
  sessions: (Outcome & { agentId: string; cwd: string })[];
};
const hash = (buf: Buffer) => createHash('sha256').update(buf).digest('hex');
function record(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
function modelIds(value: unknown, key: string): string[] | null {
  if (!Array.isArray(value) || value.length === 0) return null;
  const ids: string[] = [];
  for (const item of value) {
    if (!record(item) || typeof item[key] !== 'string' || !item[key]) return null;
    ids.push(item[key]);
  }
  return [...new Set(ids)].sort();
}
function eligible(agent: Agent): boolean {
  return agent.provider === 'codex' && !agent.archivedAt && !agent.internal &&
    !Object.hasOwn(agent.labels, 'paseo.parent-agent-id');
}
class Deadline extends Error {}
// A timeout cannot cancel an already accepted native reload. Never retry it automatically.
async function bounded<T>(operation: () => Promise<T>, ms: number): Promise<T> {
  if (ms <= 0) throw new Deadline();
  let timer: NodeJS.Timeout | undefined;
  try {
    return await Promise.race([operation(), new Promise<never>((_, reject) => {
      timer = setTimeout(() => reject(new Deadline()), ms);
    })]);
  } finally { clearTimeout(timer); }
}
function failure(error: unknown): Outcome {
  // Native transport loss/timeouts may follow acceptance. Do not expose upstream payloads.
  if (error instanceof Error && error.name === 'DaemonRpcError') return { status: 'failed', reason: 'native-operation-failed' };
  return { status: 'unknown', reason: error instanceof Deadline ? 'deadline' : 'native-operation-unconfirmed' };
}
async function targets(client: CatalogClient, call: <T>(op: () => Promise<T>) => Promise<T>): Promise<Map<string, Agent>> {
  const agents = new Map<string, Agent>();
  const cursors = new Set<string>();
  let cursor: string | undefined;
  do {
    // The native directory excludes background workspaces (including persisted agents).
    const page = await call(() => client.fetchAgents({
      includeBackground: false, filter: { includeArchived: false, includeBackground: false },
      sort: [{ key: 'created_at', direction: 'desc' }], page: { limit: 200, cursor },
    }));
    for (const { agent } of page.entries) {
      if (eligible(agent)) agents.set(agent.id, agent);
      else agents.delete(agent.id);
    }
    cursor = page.pageInfo.nextCursor ?? undefined;
    if ((page.pageInfo.hasMore && !cursor) || (cursor && cursors.has(cursor))) throw new Error('incomplete directory');
    if (cursor) cursors.add(cursor);
  } while (cursor);
  return agents;
}

export async function applyCatalog(deps: ReloadCatalogDeps, want: string): Promise<CatalogActivation> {
  const result: CatalogActivation = { catalogSHA256: want, file: { status: 'unknown' }, discovery: { status: 'skipped' }, directories: [], sessions: [] };
  const hashDeadline = Date.now() + deps.hashWaitMs;
  let content: Buffer | undefined;
  for (;;) {
    try { const bytes = deps.readCatalog(); if (hash(bytes) === want) { content = bytes; break; } }
    catch { /* kubelet atomically replaces the projection */ }
    if (Date.now() >= hashDeadline) { result.file.reason = 'projection-timeout'; return result; }
    await deps.sleep(deps.pollIntervalMs);
  }
  result.file = { status: 'succeeded' };
  let expected: string[] | null = null;
  try { const catalog: unknown = JSON.parse(content.toString('utf8')); expected = record(catalog) ? modelIds(catalog.models, 'slug') : null; }
  catch { /* invalid delivered content must not affect any process */ }
  if (!expected) { result.file = { status: 'failed', reason: 'invalid-catalog' }; return result; }

  const deadline = Date.now() + deps.operationWaitMs;
  const call = <T>(op: () => Promise<T>) => bounded(op, Math.min(deps.requestWaitMs, deadline - Date.now()));
  let client: CatalogClient;
  try { client = await deps.connect(); }
  catch (error) { result.discovery = failure(error); return result; }
  try {
    let initial: Map<string, Agent>;
    try { initial = await targets(client, call); result.discovery = { status: 'succeeded' }; }
    catch (error) { result.discovery = failure(error); return result; }
    result.sessions = [...initial.values()].map((a) => ({ agentId: a.id, cwd: a.cwd, status: 'skipped', reason: 'not-attempted' }));
    // /workspace must be refreshed even when no session exists.
    for (const cwd of new Set(['/workspace', ...[...initial.values()].map((a) => a.cwd)])) {
      const directory: Outcome & { cwd: string } = { cwd, status: 'unknown' };
      result.directories.push(directory);
      try {
        const refreshed = await call(() => client.refreshProvidersSnapshot({ cwd, providers: ['codex'] }));
        if (!refreshed.acknowledged) { Object.assign(directory, { status: 'failed', reason: 'refresh-rejected' }); continue; }
        const models = await call(() => client.listProviderModels('codex', { cwd }));
        const ids = modelIds(models.models, 'id');
        if (models.error || !ids || JSON.stringify(ids) !== JSON.stringify(expected)) {
          Object.assign(directory, { status: 'failed', reason: 'models-not-visible' });
        } else { directory.status = 'succeeded'; }
      } catch (error) { Object.assign(directory, failure(error)); }
    }
    let current: Map<string, Agent>;
    try { current = await targets(client, call); }
    catch (error) { result.discovery = failure(error); return result; }
    const confirmed = new Set(result.directories.filter((d) => d.status === 'succeeded').map((d) => d.cwd));
    for (const session of result.sessions) {
      const original = initial.get(session.agentId)!;
      const known = current.get(session.agentId);
      if (!known || known.cwd !== original.cwd || known.workspaceId !== original.workspaceId) { session.reason = 'scope-changed'; continue; }
      if (!confirmed.has(session.cwd)) { session.reason = 'directory-unconfirmed'; continue; }
      try {
        const latest = await call(() => client.fetchAgent({ agentId: session.agentId }));
        if (!latest || !eligible(latest.agent) || latest.agent.cwd !== original.cwd || latest.agent.workspaceId !== original.workspaceId) {
          session.reason = 'scope-changed'; continue;
        }
        if (hash(deps.readCatalog()) !== want) { result.file = { status: 'unknown', reason: 'projection-changed' }; break; }
        await call(() => client.refreshAgent(session.agentId));
        session.status = 'succeeded'; delete session.reason;
      } catch (error) { Object.assign(session, failure(error)); }
    }
    try { if (hash(deps.readCatalog()) !== want) result.file = { status: 'unknown', reason: 'projection-changed' }; }
    catch { result.file = { status: 'unknown', reason: 'projection-unreadable' }; }
    return result;
  } finally { await client.close(); }
}

export function registerReloadCatalog(server: IpcServer, deps: ReloadCatalogDeps): void {
  let busy = false;
  server.on('agent/refresh-codex-catalog', async (params) => {
    if (busy) throw new Error('catalog activation already in progress; retry explicitly');
    const want = params.catalogSHA256;
    if (typeof want !== 'string' || !/^[0-9a-f]{64}$/.test(want)) throw new Error('invalid catalogSHA256');
    busy = true;
    try { return await applyCatalog(deps, want); }
    finally { busy = false; }
  });
}
