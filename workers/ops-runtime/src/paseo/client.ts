import { randomUUID } from 'node:crypto';
import { DaemonClient } from '@getpaseo/client/internal/daemon-client';
import WebSocket from 'ws';

/** Connect only to this Worker's configured Paseo endpoint. */
export async function connectLocalPaseo(): Promise<DaemonClient> {
  const url = process.env.PASEO_WORKER_URL;
  if (!url?.trim()) throw new Error('PASEO_WORKER_URL is required for native operations');
  const password = process.env.PASEO_PASSWORD;
  if (!password?.trim()) throw new Error('PASEO_PASSWORD is required for native operations');
  const host = process.env.PASEO_WORKER_HOST;
  const tlsServerName = process.env.PASEO_WORKER_TLS_SERVER_NAME;
  if (!host) throw new Error('PASEO_WORKER_HOST is required for native operations');
  if (!tlsServerName) throw new Error('PASEO_WORKER_TLS_SERVER_NAME is required for native operations');
  const client = new DaemonClient({
    url,
    webSocketFactory: (address, options) => {
      const tlsOptions = {
        headers: { ...options?.headers, Host: host },
        servername: tlsServerName,
      };
      const socket = new WebSocket(address, options?.protocols, tlsOptions);
      return {
        get readyState() { return socket.readyState; },
        get bufferedAmount() { return socket.bufferedAmount; },
        send: (data) => socket.send(data),
        close: (code, reason) => socket.close(code, reason),
        on: (event, listener) => { socket.on(event, listener); },
        off: (event, listener) => { socket.off(event, listener); },
      };
    },
    clientId: `catalog-${randomUUID()}`,
    clientType: 'cli',
    password,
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
