import { readFileSync } from 'node:fs';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import type { IpcServer } from '../../ipc/index.js';
import { registerReloadCatalog } from './reload-catalog.js';

const execFileAsync = promisify(execFile);

export function registerCodexOperations(server: IpcServer): void {
  // Operations remain local to this Pod; failures never request a resource restart.
  const catalogFile = '/etc/codex-config/model-catalog.json';
  registerReloadCatalog(server, {
    readCatalog: () => readFileSync(catalogFile),
    restartPaseo: async () => {
      await execFileAsync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'restart', 'paseo-daemon'], { timeout: 30_000 });
    },
    listModels: async () => {
      const { stdout } = await execFileAsync('paseo', ['provider', 'models', 'codex', '--json', '--host', '127.0.0.1:6767'], { timeout: 15_000, maxBuffer: 1024 * 1024 });
      const models: unknown = JSON.parse(stdout);
      return models;
    },
    sleep: (ms) => new Promise<void>((resolve) => { setTimeout(resolve, ms).unref(); }),
    hashWaitMs: 120_000,
    confirmWaitMs: 90_000,
    pollIntervalMs: 2_000,
  });
}
