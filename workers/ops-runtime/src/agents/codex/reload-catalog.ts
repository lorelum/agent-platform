import { createHash } from 'node:crypto';
import type { IpcServer } from '../../ipc/index.js';
import { reloadProvider, type NativeReloadDeps, type Outcome, type ReloadResult } from '../../paseo/reload.js';

type ProjectionDeps = {
  readCatalog: () => Buffer;
  sleep: (ms: number) => Promise<void>;
  hashWaitMs: number;
  pollIntervalMs: number;
};
export type ReloadCatalogDeps = NativeReloadDeps & ProjectionDeps;

type CatalogProjection = {
  catalogSHA256: string;
  file: { status: 'succeeded' } | { status: 'unknown'; reason: 'projection-timeout' } | { status: 'failed'; reason: 'invalid-catalog' };
  modelIds: string[];
};

export type CatalogActivation = ReloadResult & { catalogSHA256: string; file: Outcome };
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

async function verifyProjection(deps: ProjectionDeps, want: string): Promise<CatalogProjection> {
  const hashDeadline = Date.now() + deps.hashWaitMs;
  let content: Buffer | undefined;
  for (;;) {
    try { const bytes = deps.readCatalog(); if (hash(bytes) === want) { content = bytes; break; } }
    catch { /* kubelet atomically replaces the projection */ }
    if (Date.now() >= hashDeadline) {
      return { catalogSHA256: want, file: { status: 'unknown', reason: 'projection-timeout' }, modelIds: [] };
    }
    await deps.sleep(deps.pollIntervalMs);
  }
  let expected: string[] | null = null;
  try { const catalog: unknown = JSON.parse(content.toString('utf8')); expected = record(catalog) ? modelIds(catalog.models, 'slug') : null; }
  catch { /* invalid delivered content must not affect any process */ }
  if (!expected) {
    return { catalogSHA256: want, file: { status: 'failed', reason: 'invalid-catalog' }, modelIds: [] };
  }
  return { catalogSHA256: want, file: { status: 'succeeded' }, modelIds: expected };
}

export async function applyCatalog(deps: ReloadCatalogDeps, want: string): Promise<CatalogActivation> {
  const { file, modelIds: expected } = await verifyProjection(deps, want);
  const result: CatalogActivation = { catalogSHA256: want, file, discovery: { status: 'skipped' }, directories: [], sessions: [] };
  if (file.status !== 'succeeded') return result;

  const native = await reloadProvider(deps, 'codex', async (client, cwd, call) => {
    const models = await call(() => client.listProviderModels('codex', { cwd }));
    const ids = modelIds(models.models, 'id');
    return !models.error && ids !== null && JSON.stringify(ids) === JSON.stringify(expected);
  }, () => hash(deps.readCatalog()) === want);
  result.discovery = native.discovery;
  result.directories = native.directories;
  result.sessions = native.sessions;
  if (native.projectionChanged) result.file = { status: 'unknown', reason: 'projection-changed' };
  return result;
}

function requireCatalogSHA(want: unknown): string {
  if (typeof want !== 'string' || !/^[0-9a-f]{64}$/.test(want)) throw new Error('invalid catalogSHA256');
  return want;
}

export function registerReloadCatalog(server: IpcServer, deps: ReloadCatalogDeps): void {
  server.on('agent/verify-codex-catalog-projection', async (params) => {
    return verifyProjection(deps, requireCatalogSHA(params.catalogSHA256));
  });
  let busy = false;
  server.on('agent/refresh-codex-catalog', async (params) => {
    if (busy) throw new Error('catalog activation already in progress; retry explicitly');
    const want = requireCatalogSHA(params.catalogSHA256);
    busy = true;
    try { return await applyCatalog(deps, want); }
    finally { busy = false; }
  });
}
