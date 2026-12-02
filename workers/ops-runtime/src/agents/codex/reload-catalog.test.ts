import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { EventEmitter, once } from 'node:events';
import { PassThrough } from 'node:stream';
import { IpcServer } from '../../ipc/index.js';
import { applyCatalog, registerReloadCatalog, type ReloadCatalogDeps } from './reload-catalog.js';
import { connectLocalPaseo } from '../../paseo/client.js';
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

test('all pages deduplicate targets, exclude non-target agents and refresh each cwd', async () => {
  const f = fixture();
  for (const agent of [
    { id: 'a', cwd: '/a' }, { id: 'b', cwd: '/b' },
    { id: 'archived', archivedAt: 'now' }, { id: 'helper', internal: true },
    { id: 'child', labels: { 'paseo.parent-agent-id': 'a' } }, { id: 'omp', provider: 'omp' },
  ]) f.agents.set(agent.id, { provider: 'codex', cwd: '/workspace', labels: {}, ...agent });
  const r = await applyCatalog(f.deps, sha);
  assert.deepEqual(f.reloaded, ['a', 'b']);
  assert.deepEqual(f.refreshed, ['/workspace', '/a', '/b'].map((cwd) => ({ cwd, providers: ['codex'] })));
  assert.equal(r.sessions.length, 2);
  assert.equal(f.listCount(), 2);
});
test('empty session set still refreshes and confirms the default directory', async () => {
  const f = fixture();
  const r = await applyCatalog(f.deps, sha);
  assert.deepEqual(r.directories, [{ cwd: '/workspace', status: 'succeeded' }]);
  assert.deepEqual(r.sessions, []);
});
test('file failure never connects, stale directory never reloads', async () => {
  const f = fixture();
  f.deps.connect = async () => { throw new Error('must not connect'); };
  assert.equal((await applyCatalog(f.deps, '0'.repeat(64))).file.status, 'unknown');
  const g = fixture();
  g.agents.set('a', { id: 'a', provider: 'codex', cwd: '/workspace', labels: {} });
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
