import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { applyOmpConfig, type OmpReloadDeps } from './index.js';
import { reloadFixture } from '../../paseo/reload-test-fixture.js';

const config = Buffer.from('enabledModels: [offline/model]\n');
const models = Buffer.from('providers: {}\n');
const configSHA = createHash('sha256').update(config).digest('hex');
const modelsSHA = createHash('sha256').update(models).digest('hex');
function fixture() {
  const shared = reloadFixture('omp');
  const { client } = shared;
  const deps: OmpReloadDeps = { readConfig: () => config, readModels: () => models, connect: async () => client, sleep: async () => {}, hashWaitMs: 0, operationWaitMs: 1000, requestWaitMs: 50, pollIntervalMs: 1 };
  return { ...shared, deps };
}

test('OMP requires both accepted files before any native operation', async () => {
  const f = fixture();
  f.deps.connect = async () => { assert.fail('must not contact daemon before both files match'); };
  assert.equal((await applyOmpConfig(f.deps, configSHA, '0'.repeat(64))).file.status, 'unknown');
  assert.equal((await applyOmpConfig(f.deps, '0'.repeat(64), modelsSHA)).file.status, 'unknown');
});
test('Paseo connection failure after delayed Secret projection preserves file evidence', async () => {
  const f = fixture();
  let projected = false;
  const projectionAtConnect: boolean[] = [];
  f.deps.hashWaitMs = 1000;
  f.deps.readModels = () => projected ? models : Buffer.from('previous revision');
  f.deps.sleep = async () => { projected = true; };
  f.deps.connect = async () => {
    projectionAtConnect.push(projected);
    throw new Error('WebSocket closed (1013)');
  };
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.deepEqual(projectionAtConnect, [true]);
  assert.deepEqual(result.file, { status: 'succeeded' });
  assert.deepEqual(result.discovery, { status: 'failed', reason: 'paseo-connection-failed' });
  assert.deepEqual(result.directories, []);
  assert.deepEqual(result.sessions, []);
});
test('recheck excludes scope changes while native failure preserves other OMP results without leaking errors', async () => {
  const f = fixture();
  for (const id of ['a', 'b', 'c', 'd', 'e', 'stopped']) f.agents.set(id, { id, provider: 'omp', cwd: '/workspace', workspaceId: 'ws-fixture', labels: {} });
  f.client.fetchAgent = async ({ agentId }) => {
    const agent = f.agents.get(agentId);
    if (agentId === 'a' && agent) agent.provider = 'codex';
    return agent ? { agent } : null;
  };
  f.client.refreshActiveAgent = async (id, _signal, expected) => {
    if (id === 'a' && expected) return 'unsupported';
    if (id === 'a') assert.fail('legacy refresh must not dispatch after the point read detects a provider change');
    if (id === 'b') return 'rejected';
    if (id === 'c') throw new Error('sensitive provider response');
    if (id === 'e') return 'unsupported';
    if (id === 'stopped') return 'next-start';
    f.reloaded.push(id);
    return 'refreshed';
  };
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.deepEqual(result.sessions.map((session) => session.status), ['skipped', 'failed', 'unknown', 'succeeded', 'failed', 'skipped']);
  assert.equal(result.sessions.find((session) => session.agentId === 'stopped')?.reason, 'next-start');
  assert.equal(result.sessions.find((session) => session.agentId === 'e')?.reason, 'protected-refresh-unavailable');
  assert.deepEqual(f.reloaded, ['d']);
  assert.doesNotMatch(JSON.stringify(result), /sensitive provider response/);
});
test('an accepted reload timeout is unknown, not retried, and does not suppress the next target', async () => {
  const f = fixture();
  for (const id of ['a', 'b']) f.agents.set(id, { id, provider: 'omp', cwd: '/workspace', workspaceId: 'ws-fixture', labels: {} });
  f.deps.requestWaitMs = 5;
  let calls = 0;
  f.client.refreshActiveAgent = async (id) => {
    calls++;
    if (id === 'a') return Promise.withResolvers<never>().promise;
    f.reloaded.push(id);
    return 'refreshed';
  };
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.deepEqual(result.sessions.map((session) => session.status), ['unknown', 'succeeded']);
  assert.equal(calls, 2);
});
test('projection changing after directory confirmation prevents native reload', async () => {
  const f = fixture();
  f.agents.set('a', { id: 'a', provider: 'omp', cwd: '/workspace', workspaceId: 'ws-fixture', labels: {} });
  f.client.listProviderModels = async () => { f.deps.readModels = () => Buffer.from('changed'); return { provider: 'omp', models: [], fetchedAt: '', requestId: '' }; };
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.equal(result.file.status, 'unknown');
  assert.deepEqual(f.reloaded, []);
});
