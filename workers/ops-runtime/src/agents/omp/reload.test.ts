import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { applyOmpConfig, type OmpReloadDeps } from './index.js';

const config = Buffer.from('enabledModels: [offline/model]\n');
const models = Buffer.from('providers: {}\n');
const configSHA = createHash('sha256').update(config).digest('hex');
const modelsSHA = createHash('sha256').update(models).digest('hex');
function fixture() {
  const agents = new Map<string, { id: string; provider: string; cwd: string; labels: Record<string, string>; archivedAt?: string; internal?: boolean; workspaceId?: string }>();
  const reloaded: string[] = [];
  const refreshed: { cwd?: string; providers?: string[] }[] = [];
  const client = {
    async close() {},
    async fetchAgents(options?: { page?: { cursor?: string } }) {
      const all = [...agents.values()];
      const second = options?.page?.cursor === 'two';
      return { entries: (second ? all.slice(1) : all.slice(0, 2)).map((agent) => ({ agent })), pageInfo: { nextCursor: !second && all.length > 1 ? 'two' : null, hasMore: !second && all.length > 1 } };
    },
    async fetchAgent({ agentId }: { agentId: string }) { const agent = agents.get(agentId); return agent ? { agent } : null; },
    async refreshProvidersSnapshot(options?: { cwd?: string; providers?: string[] }) { refreshed.push(options ?? {}); return { acknowledged: true, requestId: '' }; },
    async listProviderModels() { return { provider: 'omp', models: [], fetchedAt: '', requestId: '' }; },
    async refreshAgent(id: string) { reloaded.push(id); return { status: 'agent_refreshed' as const, agentId: id, requestId: '', timelineSize: 0 }; },
  };
  const deps: OmpReloadDeps = { readConfig: () => config, readModels: () => models, connect: async () => client, sleep: async () => {}, hashWaitMs: 0, operationWaitMs: 1000, requestWaitMs: 50, pollIntervalMs: 1 };
  return { agents, client, deps, reloaded, refreshed };
}

test('OMP requires both accepted files before any native operation', async () => {
  const f = fixture();
  f.deps.connect = async () => { assert.fail('must not contact daemon before both files match'); };
  assert.equal((await applyOmpConfig(f.deps, configSHA, '0'.repeat(64))).file.status, 'unknown');
  assert.equal((await applyOmpConfig(f.deps, '0'.repeat(64), modelsSHA)).file.status, 'unknown');
});
test('all pages deduplicate OMP top-level scope, preserve Codex and refresh every cwd', async () => {
  const f = fixture();
  for (const agent of [
    { id: 'a', cwd: '/a' }, { id: 'b', cwd: '/b' }, { id: 'codex', provider: 'codex' },
    { id: 'archived', archivedAt: 'now' }, { id: 'internal', internal: true },
    { id: 'child', labels: { 'paseo.parent-agent-id': 'a' } },
  ]) f.agents.set(agent.id, { provider: 'omp', cwd: '/workspace', labels: {}, ...agent });
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.deepEqual(f.reloaded, ['a', 'b']);
  assert.deepEqual(result.sessions.map((session) => [session.agentId, session.status]), [['a', 'succeeded'], ['b', 'succeeded']]);
  assert.deepEqual(f.refreshed, ['/workspace', '/a', '/b'].map((cwd) => ({ cwd, providers: ['omp'] })));
});
test('empty OMP target set and empty native enabled-model directory still refresh workspace', async () => {
  const f = fixture();
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.deepEqual(result.directories, [{ cwd: '/workspace', status: 'succeeded' }]);
  assert.deepEqual(result.sessions, []);
});
test('recheck excludes scope changes while native failure preserves other OMP results without leaking errors', async () => {
  const f = fixture();
  for (const id of ['a', 'b', 'c']) f.agents.set(id, { id, provider: 'omp', cwd: '/workspace', labels: {} });
  f.client.fetchAgent = async ({ agentId }) => {
    const agent = f.agents.get(agentId);
    if (agentId === 'a' && agent) agent.provider = 'codex';
    return agent ? { agent } : null;
  };
  f.client.refreshAgent = async (id) => {
    if (id === 'b') { const error = new Error('sensitive provider response'); error.name = 'DaemonRpcError'; throw error; }
    f.reloaded.push(id); return { status: 'agent_refreshed', agentId: id, requestId: '', timelineSize: 0 };
  };
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.deepEqual(result.sessions.map((session) => session.status), ['skipped', 'failed', 'succeeded']);
  assert.deepEqual(f.reloaded, ['c']);
  assert.doesNotMatch(JSON.stringify(result), /sensitive provider response/);
});
test('an accepted reload timeout is unknown, not retried, and does not suppress the next target', async () => {
  const f = fixture();
  for (const id of ['a', 'b']) f.agents.set(id, { id, provider: 'omp', cwd: '/workspace', labels: {} });
  f.deps.requestWaitMs = 5;
  let calls = 0;
  f.client.refreshAgent = async (id) => {
    calls++;
    if (id === 'a') return Promise.withResolvers<never>().promise;
    f.reloaded.push(id); return { status: 'agent_refreshed', agentId: id, requestId: '', timelineSize: 0 };
  };
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.deepEqual(result.sessions.map((session) => session.status), ['unknown', 'succeeded']);
  assert.equal(calls, 2);
});
test('projection changing after directory confirmation prevents native reload', async () => {
  const f = fixture();
  f.agents.set('a', { id: 'a', provider: 'omp', cwd: '/workspace', labels: {} });
  f.client.listProviderModels = async () => { f.deps.readModels = () => Buffer.from('changed'); return { provider: 'omp', models: [], fetchedAt: '', requestId: '' }; };
  const result = await applyOmpConfig(f.deps, configSHA, modelsSHA);
  assert.equal(result.file.status, 'unknown');
  assert.deepEqual(f.reloaded, []);
});
