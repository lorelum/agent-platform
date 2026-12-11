import { randomUUID } from 'node:crypto';
import type { DaemonClient } from '@getpaseo/client/internal/daemon-client';
import type WebSocketConnection from 'ws';
import type { ActiveRefreshResult, RefreshScope, SessionReloadClient } from './reload.js';

/** Connect only to this Worker's configured Paseo endpoint. */
export async function connectLocalPaseo(): Promise<DaemonClient & SessionReloadClient> {
  const url = process.env.PASEO_WORKER_URL;
  if (!url?.trim()) throw new Error('PASEO_WORKER_URL is required for native operations');
  const password = process.env.PASEO_PASSWORD;
  if (!password?.trim()) throw new Error('PASEO_PASSWORD is required for native operations');
  const host = process.env.PASEO_WORKER_HOST;
  const tlsServerName = process.env.PASEO_WORKER_TLS_SERVER_NAME;
  if (!host) throw new Error('PASEO_WORKER_HOST is required for native operations');
  if (!tlsServerName) throw new Error('PASEO_WORKER_TLS_SERVER_NAME is required for native operations');
  const [{ DaemonClient }, { default: WebSocket }] = await Promise.all([
    import('@getpaseo/client/internal/daemon-client'),
    import('ws'),
  ]);
  let socket: WebSocketConnection | undefined;
  const client = new DaemonClient({
    url,
    webSocketFactory: (address, options) => {
      const tlsOptions = {
        headers: { ...options?.headers, Host: host },
        servername: tlsServerName,
      };
      const connection = new WebSocket(address, options?.protocols, tlsOptions);
      socket = connection;
      return {
        get readyState() { return connection.readyState; },
        get bufferedAmount() { return connection.bufferedAmount; },
        send: (data) => connection.send(data),
        close: (code, reason) => connection.close(code, reason),
        on: (event, listener) => { connection.on(event, listener); },
        off: (event, listener) => { connection.off(event, listener); },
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
    return Object.assign(client, {
      isReloadConnectionOpen: () => client.isConnected && socket?.readyState === WebSocket.OPEN,
      async refreshActiveAgent(agentId: string, signal: AbortSignal, expected?: RefreshScope): Promise<ActiveRefreshResult> {
        const connection = socket;
        if (!client.isConnected || connection?.readyState !== WebSocket.OPEN) {
          throw new Error('Paseo connection closed');
        }
        signal.throwIfAborted();
        const requestId = randomUUID();
        const request = expected
          ? { type: 'refresh_scoped_active_agent_request', agentId, requestId, expected }
          : { type: 'refresh_active_agent_request', agentId, requestId };
        const { promise, resolve, reject } = Promise.withResolvers<ActiveRefreshResult>();
        const unsubscribe = client.subscribeRawMessages((message) => {
          if (message.type === 'status' && message.payload.status === 'agent_refreshed' &&
              message.payload.requestId === requestId && message.payload.agentId === agentId) {
            resolve('refreshed');
          } else if (message.type === 'rpc_error' && message.payload.requestId === requestId) {
            if (message.payload.code === 'unknown_schema') resolve('unsupported');
            else if (message.payload.code === 'agent_refresh_next_start') resolve('next-start');
            else if (message.payload.code === 'agent_refresh_scope_changed') resolve('scope-changed');
            else if (message.payload.code === 'agent_refresh_rejected') resolve('rejected');
            else reject(new Error('Paseo refresh unconfirmed'));
          }
        });
        const abort = () => reject(signal.reason);
        const disconnect = () => reject(new Error('Paseo connection closed'));
        signal.addEventListener('abort', abort, { once: true });
        connection.once('close', disconnect);
        try {
          // The pinned SDK already parses these replies, but lacks the outbound schema.
          connection.send(JSON.stringify({ type: 'session', message: request }), (error) => {
            if (error) reject(new Error('Paseo refresh send failed'));
          });
          return await promise;
        } finally {
          unsubscribe();
          signal.removeEventListener('abort', abort);
          connection.off('close', disconnect);
        }
      },
    });
  } catch (error) {
    await client.close();
    throw error;
  }
}
