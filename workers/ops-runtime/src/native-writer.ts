import type { IpcServer } from './ipc/index.js';

// Process-owned, not connection-owned: caller loss never releases a running writer.
const writers = new WeakSet<IpcServer>();
export function writerBusy(server: IpcServer): boolean { return writers.has(server); }
export async function withNativeWriter<T>(server: IpcServer, operation: () => Promise<T>): Promise<T> {
  if (writers.has(server)) throw new Error('native-writer-busy');
  writers.add(server);
  try { return await operation(); }
  finally { writers.delete(server); }
}
