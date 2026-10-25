import { createHash } from 'node:crypto';
import type { IpcServer } from '../../ipc/index.js';
import { reloadProvider, type NativeReloadDeps, type Outcome, type ReloadResult } from '../../paseo/reload.js';

export type ReloadCatalogDeps = NativeReloadDeps & {
  readCatalog: () => Buffer;
  sleep: (ms: number) => Promise<void>;
  hashWaitMs: number;
  pollIntervalMs: number;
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
