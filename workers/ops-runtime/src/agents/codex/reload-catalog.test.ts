import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { EventEmitter, once } from 'node:events';
import { PassThrough } from 'node:stream';
import { WebSocketServer } from 'ws';
import { IpcServer } from '../../ipc/index.js';
import { applyCatalog, registerReloadCatalog, type ReloadCatalogDeps } from './reload-catalog.js';
import { connectLocalPaseo } from '../../paseo/client.js';
import { reloadSessions } from '../../paseo/reload.js';
import { reloadFixture } from '../../paseo/reload-test-fixture.js';

const catalog = Buffer.from(JSON.stringify({ models: [{ slug: 'new-model' }] }));
const sha = createHash('sha256').update(catalog).digest('hex');
function fixture() {
  const shared = reloadFixture('codex');
  const { client } = shared;
  const deps: ReloadCatalogDeps = { readCatalog: () => catalog, connect: async () => client, sleep: async () => {}, hashWaitMs: 0, operationWaitMs: 1000, requestWaitMs: 50, pollIntervalMs: 1 };
  return { ...shared, deps };
}

test('native Paseo connection requires the Worker endpoint and password', async (t) => {
  const previousURL = process.env.PASEO_WORKER_URL;
  const previousPassword = process.env.PASEO_PASSWORD;
  t.after(() => {
    if (previousURL === undefined) delete process.env.PASEO_WORKER_URL;
    else process.env.PASEO_WORKER_URL = previousURL;
    if (previousPassword === undefined) delete process.env.PASEO_PASSWORD;
    else process.env.PASEO_PASSWORD = previousPassword;
  });
  delete process.env.PASEO_WORKER_URL;
  await assert.rejects(connectLocalPaseo, /PASEO_WORKER_URL is required/);
  process.env.PASEO_WORKER_URL = 'wss://worker.example.test/ws';
  delete process.env.PASEO_PASSWORD;
  await assert.rejects(connectLocalPaseo, /PASEO_PASSWORD is required/);
});

test('scoped refresh correlates replies and falls back only to the older protected request', async (t) => {
  const server = new WebSocketServer({ host: '127.0.0.1', port: 0 });
  t.after(async () => {
    for (const socket of server.clients) socket.terminate();
    const closed = once(server, 'close');
    server.close();
    await closed;
  });
  await once(server, 'listening');
  const address = server.address();
  assert.ok(address && typeof address === 'object');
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
  const received: [string, string, unknown][] = [];
  server.on('connection', (socket) => {
    const send = (type: string, payload: Record<string, unknown>) => socket.send(JSON.stringify({ type: 'session', message: { type, payload } }));
    socket.on('message', (frame) => {
      const envelope = JSON.parse(frame.toString());
      if (envelope.type === 'hello') {
        send('status', { status: 'server_info', serverId: 'fixture-central' });
        return;
      }
      if (envelope.type !== 'session') return;
      const { type, agentId, requestId, expected } = envelope.message;
      if (type !== 'refresh_scoped_active_agent_request' && type !== 'refresh_active_agent_request' && type !== 'refresh_agent_request') return;
      received.push([type, agentId, expected]);
      const unsupported = { code: 'unknown_schema', error: 'Unknown request' };
      if (agentId === 'old' && type === 'refresh_scoped_active_agent_request') {
        send('rpc_error', { ...unsupported, requestId });
      } else if (agentId === 'busy') {
        send('rpc_error', { code: 'agent_refresh_rejected', error: 'Rejected', requestId });
      } else if (agentId === 'stopped') {
        send('rpc_error', { code: 'agent_refresh_next_start', error: 'Refresh deferred until next start', requestId });
      } else if (agentId === 'moved') {
        send('rpc_error', { code: 'agent_refresh_scope_changed', error: 'Scope changed', requestId });
      } else if (agentId === 'ambiguous') {
        send('rpc_error', { code: 'internal_error', error: 'Unconfirmed', requestId });
      } else {
        send('rpc_error', { ...unsupported, requestId: 'other-request' });
        send('status', { status: 'agent_refreshed', agentId: 'other-agent', requestId, timelineSize: 0 });
        send('status', { status: 'agent_refreshed', agentId, requestId, timelineSize: 0 });
      }
    });
  });
  const client = await connectLocalPaseo();
  try {
    const expected = { provider: 'codex', cwd: '/workspace', workspaceId: 'ws-fixture' } as const;
    assert.equal(await client.refreshActiveAgent('new', AbortSignal.timeout(1000), expected), 'refreshed');
    assert.equal(await client.refreshActiveAgent('busy', AbortSignal.timeout(1000), expected), 'rejected');
    assert.equal(await client.refreshActiveAgent('stopped', AbortSignal.timeout(1000), expected), 'next-start');
    const f = fixture();
    for (const id of ['old', 'moved', 'ambiguous']) f.agents.set(id, { ...expected, id, labels: {} });
    const result = await reloadSessions({
      ...f.deps,
      connect: async () => ({ ...f.client, refreshActiveAgent: client.refreshActiveAgent }),
    }, 'codex');
    assert.deepEqual(result.sessions.map(({ status, reason }) => [status, reason]), [
      ['succeeded', undefined], ['skipped', 'scope-changed'], ['unknown', 'native-operation-unconfirmed'],
    ]);
    assert.deepEqual(received, [
      ...['new', 'busy', 'stopped', 'old'].map((id) => ['refresh_scoped_active_agent_request', id, expected]),
      ['refresh_active_agent_request', 'old', undefined],
      ...['moved', 'ambiguous'].map((id) => ['refresh_scoped_active_agent_request', id, expected]),
    ]);
  } finally { await client.close(); }
});

test('all pages deduplicate targets, exclude non-target agents and refresh each cwd', async () => {
  const f = fixture();
  for (const agent of [
    { id: 'a', cwd: '/a' }, { id: 'b', cwd: '/b' },
    { id: 'archived', archivedAt: 'now' }, { id: 'helper', internal: true },
    { id: 'child', labels: { 'paseo.parent-agent-id': 'a' } }, { id: 'omp', provider: 'omp' },
  ]) f.agents.set(agent.id, { provider: 'codex', cwd: '/workspace', workspaceId: 'ws-fixture', labels: {}, ...agent });
  const r = await applyCatalog(f.deps, sha);
  assert.deepEqual(f.reloaded, ['a', 'b']);
  assert.deepEqual(f.refreshed, ['/workspace', '/a', '/b'].map((cwd) => ({ cwd, providers: ['codex'] })));
  assert.equal(r.sessions.length, 2);
  assert.equal(f.listCount(), 1);
});
test('empty session set still refreshes and confirms the default directory', async () => {
  const f = fixture();
  const r = await applyCatalog(f.deps, sha);
  assert.deepEqual(r.directories, [{ cwd: '/workspace', status: 'succeeded' }]);
  assert.deepEqual(r.sessions, []);
});
test('connection failure after file projection reports that native reload never started', async () => {
  const f = fixture();
  f.deps.connect = async () => { throw new Error('Worker is unavailable'); };
  const result = await applyCatalog(f.deps, sha);
  assert.equal(result.file.status, 'succeeded');
  assert.deepEqual(result.discovery, { status: 'failed', reason: 'paseo-connection-failed' });
  assert.deepEqual(result.sessions, []);
});
test('file failure never connects, stale directory never reloads', async () => {
  const f = fixture();
  f.deps.connect = async () => { throw new Error('must not connect'); };
  assert.equal((await applyCatalog(f.deps, '0'.repeat(64))).file.status, 'unknown');
  const g = fixture();
  g.agents.set('a', { id: 'a', provider: 'codex', cwd: '/workspace', workspaceId: 'ws-fixture', labels: {} });
  g.client.listProviderModels = async () => ({ provider: 'codex', models: [], fetchedAt: '', requestId: '' });
  const r = await applyCatalog(g.deps, sha);
  assert.equal(r.directories[0].status, 'failed');
  assert.equal(r.sessions[0].reason, 'directory-unconfirmed');
  assert.deepEqual(g.reloaded, []);
});
test('repeated cursor fails discovery rather than applying a truncated target set', async () => {
  const f = fixture();
  f.client.fetchAgents = async () => ({ entries: [], pageInfo: { nextCursor: 'second', hasMore: true } });
  const r = await applyCatalog(f.deps, sha);
  assert.equal(r.discovery.status, 'unknown');
  assert.deepEqual(f.refreshed, []);
});

test('retired shared restart method is refused; concurrent applications are not queued', async () => {
  const f = fixture();
  const gate = new EventEmitter();
  f.deps.connect = async () => { await once(gate, 'release'); return f.client; };
  const input = new PassThrough(), output = new PassThrough();
  const server = new IpcServer('test');
  registerReloadCatalog(server, f.deps);
  server.attach(input, output, () => {});
  const send = (id: number, method = 'agent/refresh-codex-catalog') => {
    input.write(JSON.stringify({ id, method, params: { catalogSHA256: sha } }) + '\n');
  };
  const old = once(output, 'data'); send(1, 'agent/apply-codex-catalog');
  assert.equal(JSON.parse((await old)[0].toString()).error.code, -32601);
  send(2);
  const rejected = once(output, 'data'); send(3);
  assert.equal(JSON.parse((await rejected)[0].toString()).error.code, -32000);
  const completed = once(output, 'data'); gate.emit('release');
  assert.deepEqual(JSON.parse((await completed)[0].toString()), {
    id: 2,
    result: {
      catalogSHA256: sha,
      file: { status: 'succeeded' },
      discovery: { status: 'succeeded' },
      directories: [{ cwd: '/workspace', status: 'succeeded' }],
      sessions: [],
    },
  });
  assert.deepEqual(f.refreshed, [{ cwd: '/workspace', providers: ['codex'] }]);
  input.end();
});
