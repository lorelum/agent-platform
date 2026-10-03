/** IPC channel diagnostics, not a whole-worker activity or idle signal.
 * appServer has three states; connections counts authenticated active connections.
 * No credentials are exposed. Automatic idle reclamation and its local counter are retired.
 */
import type { IpcServer } from '../ipc/index.js';

export type StatusAppServer = { readonly connected: boolean };

export function registerStatusHandlers(
  server: IpcServer,
  deps: { appServer: StatusAppServer | null },
): void {
  const { appServer } = deps;
  server.on('agent/status', async () => {
    const appServerState: 'connected' | 'disconnected' | 'unknown' =
      appServer !== null ? (appServer.connected ? 'connected' : 'disconnected') : 'unknown';
    return { appServer: appServerState, connections: server.authenticatedConnections };
  });
}
