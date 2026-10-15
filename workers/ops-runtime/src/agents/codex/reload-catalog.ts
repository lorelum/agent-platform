/** Codex-only activation: file projection, Paseo restart, then Paseo model visibility.
 * Model visibility is not a promise that interrupted conversations resumed.
 */
import { createHash } from 'node:crypto';
import type { IpcServer } from '../../ipc/index.js';

export type ReloadCatalogDeps = {
  readCatalog: () => Buffer;
  restartPaseo: () => Promise<void>;
  listModels: () => Promise<unknown>;
  sleep: (ms: number) => Promise<void>;
  hashWaitMs: number;
  confirmWaitMs: number;
  pollIntervalMs: number;
};
function sha256Hex(buf: Buffer): string { return createHash('sha256').update(buf).digest('hex'); }
function record(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}
function modelIds(value: unknown, key: string): string[] | null {
  if (!Array.isArray(value) || value.length === 0) return null;
  const ids: string[] = [];
  for (const item of value) {
    if (!record(item) || typeof item[key] !== 'string') return null;
    ids.push(item[key]);
  }
  return ids.sort();
}
async function waitCatalogHash(deps: ReloadCatalogDeps, want: string): Promise<Buffer> {
  const start = Date.now();
  for (;;) {
    try {
      const content = deps.readCatalog();
      if (sha256Hex(content) === want) return content;
    } catch {
      // 文件暂不可读（kubelet 原子换 ..data 的窗口）——按未匹配继续等
    }
    if (Date.now() - start >= deps.hashWaitMs) {
      throw new Error(`等待 model-catalog.json 刷新超时（${deps.hashWaitMs}ms 内 hash 未匹配）`);
    }
    await deps.sleep(deps.pollIntervalMs);
  }
}

export function registerReloadCatalog(server: IpcServer, deps: ReloadCatalogDeps): void {
  let busy = false;
  server.on('agent/apply-codex-catalog', async (params) => {
    if (busy) throw new Error('catalog activation already in progress; retry explicitly');
    busy = true;
    try {
      const want = params.catalogSHA256;
      if (typeof want !== 'string' || !/^[0-9a-f]{64}$/.test(want)) throw new Error('invalid catalogSHA256');
      const content = await waitCatalogHash(deps, want);
      const catalog: unknown = JSON.parse(content.toString('utf8'));
      const expected = record(catalog) ? modelIds(catalog.models, 'slug') : null;
      if (!expected) throw new Error('catalog file delivered but invalid models; no process operation attempted');
      try { await deps.restartPaseo(); }
      catch { throw new Error('catalog file delivered; Paseo restart failed or unknown; Pod preserved'); }
      const start = Date.now();
      for (;;) {
        try {
          const observed = modelIds(await deps.listModels(), 'id');
          if (observed && JSON.stringify(observed) === JSON.stringify(expected) && sha256Hex(deps.readCatalog()) === want) {
            return { restarted: true, catalogSHA256: want, verification: 'paseo-model-list' };
          }
        } catch { /* bounded retry; do not expose CLI errors or credentials */ }
        if (Date.now() - start >= deps.confirmWaitMs) {
          throw new Error('catalog file delivered; Paseo restart command completed; model visibility confirmation timed out, activation unknown; Pod preserved');
        }
        await deps.sleep(deps.pollIntervalMs);
      }
    } finally { busy = false; }
  });
}
