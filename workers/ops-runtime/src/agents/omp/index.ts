import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { setTimeout as sleep } from 'node:timers/promises';
import type { IpcServer } from '../../ipc/index.js';
import { connectLocalPaseo } from '../../paseo/client.js';
import { reloadProvider, type NativeReloadDeps, type Outcome, type ReloadResult } from '../../paseo/reload.js';

export type OmpActivation = ReloadResult & { configSHA256: string; modelsSHA256: string; file: Outcome };
export type OmpReloadDeps = NativeReloadDeps & {
  readConfig: () => Buffer;
  readModels: () => Buffer;
  sleep: (ms: number) => Promise<void>;
  hashWaitMs: number;
  pollIntervalMs: number;
};

export async function applyOmpConfig(deps: OmpReloadDeps, configSHA256: string, modelsSHA256: string): Promise<OmpActivation> {
  const result: OmpActivation = { configSHA256, modelsSHA256, file: { status: 'unknown' }, discovery: { status: 'skipped' }, directories: [], sessions: [] };
  // kubelet swaps the projected directory atomically. Both files must match the accepted snapshot.
  const current = () => createHash('sha256').update(deps.readConfig()).digest('hex') === configSHA256 &&
    createHash('sha256').update(deps.readModels()).digest('hex') === modelsSHA256;
  const projectionStart = performance.now();
  const deadline = Date.now() + deps.hashWaitMs;
  try {
    for (;;) {
      try { if (current()) break; } catch { /* projection may be in transit */ }
      if (Date.now() >= deadline) { result.file.reason = 'projection-timeout'; return result; }
      await deps.sleep(deps.pollIntervalMs);
    }
    result.file = { status: 'succeeded' };
  } finally {
    process.stderr.write(`[paseo] native projection timing provider=omp projection_ms=${Math.round(performance.now() - projectionStart)} status=${result.file.status}\n`);
  }
  const native = await reloadProvider(deps, 'omp', async (client, cwd, call) => {
    const models = await call(() => client.listProviderModels('omp', { cwd }));
    // OMP owns enabledModels, model kinds and role resolution. An empty native list is valid.
    return !models.error && Array.isArray(models.models);
  }, current);
  result.discovery = native.discovery;
  result.directories = native.directories;
  result.sessions = native.sessions;
  if (native.projectionChanged) result.file = { status: 'unknown', reason: 'projection-changed' };
  return result;
}

export function registerOmpOperations(server: IpcServer, deps: OmpReloadDeps = {
  readConfig: () => readFileSync('/etc/omp-config/config.yml'),
  readModels: () => readFileSync('/etc/omp-config/models.yml'),
  connect: connectLocalPaseo,
  sleep: (ms) => sleep(ms, undefined, { ref: false }),
  hashWaitMs: 120_000,
  operationWaitMs: 110_000,
  requestWaitMs: 30_000,
  pollIntervalMs: 2_000,
}): void {
  let busy = false;
  server.on('agent/refresh-omp-config', async (params) => {
    const { configSHA256, modelsSHA256 } = params;
    if (typeof configSHA256 !== 'string' || !/^[0-9a-f]{64}$/.test(configSHA256) ||
        typeof modelsSHA256 !== 'string' || !/^[0-9a-f]{64}$/.test(modelsSHA256)) throw new Error('invalid OMP file hashes');
    if (busy) throw new Error('OMP activation already in progress; retry explicitly');
    busy = true;
    try { return await applyOmpConfig(deps, configSHA256, modelsSHA256); }
    finally { busy = false; }
  });
}
