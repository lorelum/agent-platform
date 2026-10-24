import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { EventEmitter, once } from 'node:events';
import { PassThrough } from 'node:stream';
import { IpcServer } from '../../ipc/index.js';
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
test('recheck skips newly archived targets; one native failure does not suppress other reloads', async () => {
  const f = fixture();
  for (const id of ['a', 'b', 'c']) f.agents.set(id, { id, provider: 'codex', cwd: '/workspace', labels: {} });
  f.client.fetchAgent = async ({ agentId }) => {
    const agent = f.agents.get(agentId);
    if (agentId === 'a' && agent) agent.archivedAt = 'now';
    return agent ? { agent } : null;
  };
  f.client.refreshAgent = async (id) => {
    if (id === 'b') { const error = new Error('private upstream payload'); error.name = 'DaemonRpcError'; throw error; }
    f.reloaded.push(id); return { status: 'agent_refreshed', agentId: id, requestId: '', timelineSize: 0 };
  };
  const r = await applyCatalog(f.deps, sha);
  assert.deepEqual(r.sessions.map((s) => s.status), ['skipped', 'failed', 'succeeded']);
  assert.deepEqual(f.reloaded, ['c']);
  assert.doesNotMatch(JSON.stringify(r), /private upstream/);
});
test('reload timeout remains unknown and is never retried', async () => {
  const f = fixture(); let calls = 0;
  f.agents.set('a', { id: 'a', provider: 'codex', cwd: '/workspace', labels: {} });
  f.deps.requestWaitMs = 5;
  f.client.refreshAgent = async () => { calls++; return new Promise(() => {}); };
  const r = await applyCatalog(f.deps, sha);
  assert.equal(r.sessions[0].status, 'unknown');
  assert.equal(calls, 1);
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
  const completed = once(output, 'data'); gate.emit('release'); await completed;
  assert.deepEqual(f.refreshed, [{ cwd: '/workspace', providers: ['codex'] }]);
  input.end();
});
