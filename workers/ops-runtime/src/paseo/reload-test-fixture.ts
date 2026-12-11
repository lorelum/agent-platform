import { once } from 'node:events';
import type { TestContext } from 'node:test';
import { WebSocketServer, type WebSocket } from 'ws';
import type { ActiveRefreshResult, RefreshScope } from './reload.js';

type Request = { type: string; requestId: string; agentId: string; expected?: RefreshScope; page?: { cursor?: string } };
type Send = (type: string, payload: Record<string, unknown>) => void;

export async function reloadWebSocket(t: TestContext, handle: (request: Request, send: Send, socket: WebSocket) => void) {
  const server = new WebSocketServer({ host: '127.0.0.1', port: 0 });
  t.after(async () => {
    for (const socket of server.clients) socket.terminate();
    const closed = once(server, 'close');
    server.close();
    await closed;
  });
  await once(server, 'listening');
  const address = server.address();
  if (!address || typeof address === 'string') throw new Error('Expected a TCP fixture address');
  for (const [key, value] of Object.entries({
    PASEO_WORKER_URL: `ws://127.0.0.1:${address.port}/ws`,
    PASEO_PASSWORD: 'fixture-password',
    PASEO_WORKER_HOST: 'worker.example.test',
    PASEO_WORKER_TLS_SERVER_NAME: 'worker.example.test',
  })) {
    const previous = process.env[key];
    process.env[key] = value;
    t.after(() => {
      if (previous === undefined) delete process.env[key];
      else process.env[key] = previous;
    });
  }
  const connections: { closed: Promise<void> }[] = [];
  server.on('connection', (socket) => {
    connections.push({ closed: once(socket, 'close').then(() => {}) });
    const send: Send = (type, payload) => socket.send(JSON.stringify({ type: 'session', message: { type, payload } }));
    socket.on('message', (frame) => {
      const envelope = JSON.parse(frame.toString());
      if (envelope.type === 'hello') send('status', { status: 'server_info', serverId: 'fixture-central' });
      else if (envelope.type === 'session') handle(envelope.message, send, socket);
    });
  });
  return connections;
}

// Stateful local-daemon fixture shared by the two native reload boundary suites.
export function reloadFixture(provider: 'codex' | 'omp') {
  const agents = new Map<string, { id: string; provider: string; cwd: string; labels: Record<string, string>; archivedAt?: string; internal?: boolean; workspaceId?: string }>();
  const reloaded: string[] = [];
  const refreshed: { cwd?: string; providers?: string[] }[] = [];
  let lists = 0;
  const client = {
    async close() {},
    isReloadConnectionOpen: () => true,
    async fetchAgents(options?: { page?: { cursor?: string } }) {
      if (!options?.page?.cursor) lists++;
      const all = [...agents.values()];
      const second = options?.page?.cursor === 'second';
      return { entries: (second ? all.slice(1) : all.slice(0, 2)).map((agent) => ({ agent })), pageInfo: { nextCursor: !second && all.length > 1 ? 'second' : null, hasMore: !second && all.length > 1 } };
    },
    async fetchAgent({ agentId }: { agentId: string }) { const agent = agents.get(agentId); return agent ? { agent } : null; },
    async refreshProvidersSnapshot(options?: { cwd?: string; providers?: string[] }) { refreshed.push(options ?? {}); return { acknowledged: true, requestId: '' }; },
    async listProviderModels() { return { provider, models: provider === 'codex' ? [{ provider, id: 'new-model', label: 'New' }] : [], fetchedAt: '', requestId: '' }; },
    async refreshActiveAgent(id: string, _signal: AbortSignal, _expected?: RefreshScope): Promise<ActiveRefreshResult> {
      reloaded.push(id);
      return 'refreshed';
    },
  };
  return { agents, client, reloaded, refreshed, listCount: () => lists };
}
