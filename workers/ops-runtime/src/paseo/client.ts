import { randomUUID } from 'node:crypto';
import { DaemonClient } from '@getpaseo/client/internal/daemon-client';

/** A single Pod-local daemon, never the SDK's cross-host client. */
export async function connectLocalPaseo(connectTimeoutMs = 10_000): Promise<DaemonClient> {
  const client = new DaemonClient({
    url: 'ws://127.0.0.1:6767/ws',
    clientId: `catalog-${randomUUID()}`,
    clientType: 'cli',
    password: process.env.PASEO_PASSWORD,
    connectTimeoutMs,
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
