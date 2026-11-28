import { randomUUID } from 'node:crypto';
import { DaemonClient } from '@getpaseo/client/internal/daemon-client';

import { currentPaseoMaintenanceGrant } from '../ipc/index.js';
import { connectMaintenancePaseo } from './maintenance-client.js';
import type { ReloadClient } from './reload.js';

export async function connectReloadPaseo(): Promise<ReloadClient> {
  if (process.env.PASEO_LINK_VERSION === 'remote-v1') {
    const grant = currentPaseoMaintenanceGrant();
    if (!grant) throw new Error('Paseo maintenance grant unavailable');
    return connectMaintenancePaseo(grant);
  }
  const client = new DaemonClient({
    url: 'ws://127.0.0.1:6767/ws',
    clientId: `catalog-${randomUUID()}`,
    clientType: 'cli',
    password: process.env.PASEO_PASSWORD,
    connectTimeoutMs: 10_000,
    reconnect: { enabled: false },
    // SDK defaults log payloads to stdout; IPC and credential boundaries forbid that.
    logger: {
      debug: () => {},
      info: () => {},
      warn: () => { process.stderr.write('[paseo] native client warning\n'); },
      error: () => { process.stderr.write('[paseo] native client error\n'); },
    },
  });
  try {
    await client.connect();
    return client;
  } catch (error) {
    await client.close();
    throw error;
  }
}
