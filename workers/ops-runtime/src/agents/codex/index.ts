import { readFileSync } from 'node:fs';
import type { IpcServer } from '../../ipc/index.js';
import { connectReloadPaseo } from '../../paseo/client.js';
import { registerReloadCatalog } from './reload-catalog.js';

export function registerCodexOperations(server: IpcServer): void {
  registerReloadCatalog(server, {
    readCatalog: () => readFileSync('/etc/codex-config/model-catalog.json'),
    connect: connectReloadPaseo,
    sleep: (ms) => new Promise<void>((resolve) => { setTimeout(resolve, ms).unref(); }),
    hashWaitMs: 120_000,
    operationWaitMs: 110_000,
    requestWaitMs: 30_000,
    pollIntervalMs: 2_000,
  });
}
