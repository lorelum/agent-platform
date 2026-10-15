/** Authenticated IPC connections only; not session activity or whole-worker health. */
import type { IpcServer } from '../ipc/index.js';
export function registerStatusHandlers(server: IpcServer): void {
  server.on('agent/status', async () => ({ connections: server.authenticatedConnections }));
}
