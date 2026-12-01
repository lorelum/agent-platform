import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { EventEmitter, once } from 'node:events';
import { PassThrough } from 'node:stream';
import { IpcServer, PROTOCOL_VERSION } from '../../ipc/index.js';
import { applyCatalog, registerReloadCatalog, type ReloadCatalogDeps } from './reload-catalog.js';
import { reloadFixture } from '../../paseo/reload-test-fixture.js';

const catalog = Buffer.from(JSON.stringify({ models: [{ slug: 'new-model' }] }));
const sha = createHash('sha256').update(catalog).digest('hex');
function fixture() {
  const shared = reloadFixture('codex');
  const { client } = shared;
  const deps: ReloadCatalogDeps = { readCatalog: () => catalog, connect: async () => client, sleep: async () => {}, hashWaitMs: 0, operationWaitMs: 1000, requestWaitMs: 50, pollIntervalMs: 1 };
  return { ...shared, deps };
}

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

test('isolated projection verification reports observed bytes and never connects to Paseo', { timeout: 5_000 }, async (t) => {
  const f = fixture();
  let connects = 0;
  f.deps.connect = async () => { connects++; return f.client; };
  const input = new PassThrough(), output = new PassThrough();
  t.after(() => { input.destroy(); output.destroy(); });
  const server = new IpcServer('test');
  const testToken = 'projection-fixture';
  server.requireAuth = true;
  server.tokenProvider = () => Buffer.from(testToken);
  registerReloadCatalog(server, f.deps);
  server.attach(input, output, () => input.destroy());
  let id = 0;
  const request = async (method: string, params: object) => {
    const response = once(output, 'data');
    input.write(JSON.stringify({ id: ++id, method, params }) + '\n');
    return JSON.parse((await response)[0].toString());
  };
  const verify = async (catalogSHA256: string) => {
    const frame = await request('agent/verify-codex-catalog-projection', { catalogSHA256 });
    assert.equal(frame.id, id);
    return frame.result;
  };
  const hello = await request('hello', { protocolVersion: PROTOCOL_VERSION, token: testToken });
  assert.equal(hello.result?.ok, true);

  const delivery = Buffer.from(JSON.stringify({ models: ['zeta', 'alpha', '\ue000', 'alpha', '😀'].map((slug) => ({ slug })) }));
  const want = createHash('sha256').update(delivery).digest('hex');
  const missing = () => { throw new Error('projection temporarily unreadable'); };
  let poll = 0;
  f.deps.hashWaitMs = 1_000;
  f.deps.sleep = async () => { poll++; };
  f.deps.readCatalog = () => poll === 0 ? missing() : poll === 1 ? catalog : delivery;
  assert.deepEqual(await verify(want), {
    catalogSHA256: want,
    file: { status: 'succeeded' },
    modelIds: ['alpha', 'zeta', '😀', '\ue000'],
  });

  f.deps.hashWaitMs = 0;
  for (const read of [missing, () => catalog]) {
    f.deps.readCatalog = read;
    assert.deepEqual(await verify(want), {
      catalogSHA256: want, file: { status: 'unknown', reason: 'projection-timeout' }, modelIds: [],
    });
  }
  for (const invalid of ['{', '{"models":[{"id":"not-a-slug"}]}']) {
    const bytes = Buffer.from(invalid);
    const invalidSHA = createHash('sha256').update(bytes).digest('hex');
    f.deps.readCatalog = () => bytes;
    assert.deepEqual(await verify(invalidSHA), {
      catalogSHA256: invalidSHA, file: { status: 'failed', reason: 'invalid-catalog' }, modelIds: [],
    });
  }
  assert.equal(connects, 0);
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
  const verified = once(output, 'data'); send(4, 'agent/verify-codex-catalog-projection');
  assert.deepEqual(JSON.parse((await verified)[0].toString()), {
    id: 4, result: { catalogSHA256: sha, file: { status: 'succeeded' }, modelIds: ['new-model'] },
  });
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
