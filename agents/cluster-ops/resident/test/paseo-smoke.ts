import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { DaemonClient } from '../../../../workers/resident/node_modules/@getpaseo/client/dist/daemon-client.js';
import config from '../paseo-config.json';
import { git } from '../src/worktree';

const root = mkdtempSync(join(tmpdir(), 'cluster-ops-paseo-'));
const workspace = join(root, 'fixture');
const agent = join(root, 'omp');
mkdirSync(workspace);
mkdirSync(agent);
git(workspace, ['init', '-b', 'cluster-ops/fixture-002']);
git(workspace, ['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--allow-empty', '-m', 'fixture base']);
writeFileSync(join(workspace, 'untracked.txt'), 'paseo-changes-fixture\n');
const socket = Bun.listen({ hostname: '127.0.0.1', port: 0, socket: { data() {} } });
const port = socket.port;
socket.stop();
const fixture = structuredClone(config);
fixture.daemon.listen = `127.0.0.1:${port}`;
fixture.daemon.hostnames.push('127.0.0.1');
fixture.agents.providers['cluster-ops'].command = [process.execPath, fileURLToPath(new URL('../src/main.ts', import.meta.url))];
writeFileSync(join(root, 'config.json'), JSON.stringify(fixture));
writeFileSync(join(agent, 'config.yml'), JSON.stringify({ setupVersion: 2, enabledModels: ['fixture/fixture'] }));
writeFileSync(join(agent, 'models.yml'), JSON.stringify({ providers: { fixture: {
  api: 'openai-completions', baseUrl: 'http://127.0.0.1:9', apiKey: 'fixture',
  models: [{ id: 'fixture', name: 'Fixture', input: ['text'], contextWindow: 64_000, maxTokens: 4_096 }],
} } }));
const daemonEntry = fileURLToPath(new URL('../../../../workers/resident/node_modules/@getpaseo/server/dist/server/server/daemon-worker.js', import.meta.url));
const daemon = Bun.spawn(['node', daemonEntry, '--no-relay', '--no-inject-mcp', '--no-web-ui'], {
  cwd: workspace, env: { ...process.env, PASEO_HOME: root, PI_CODING_AGENT_DIR: agent, XDG_DATA_HOME: root, XDG_CACHE_HOME: root, XDG_STATE_HOME: root },
  stdout: Bun.file(join(root, 'daemon.log')), stderr: 'inherit',
});
const client = new DaemonClient({ url: `ws://127.0.0.1:${port}/ws`, clientId: 'cluster-ops-smoke', clientType: 'cli', connectTimeoutMs: 10_000 });
try {
  await client.connect();
  const models = await client.listProviderModels('cluster-ops', { cwd: workspace });
  assert.ok(!models.error, models.error ?? undefined);
  assert.ok(models.models.some(model => model.id === 'fixture/fixture'));
  const session = await client.createAgent({ provider: 'cluster-ops', model: 'fixture/fixture', cwd: workspace });
  assert.equal(session.provider, 'cluster-ops');
  assert.equal(session.cwd, workspace);
  const changes = await client.getCheckoutDiff(session.cwd, { mode: 'uncommitted' });
  assert.match(JSON.stringify(changes), /untracked\.txt/);
  console.log('Paseo 0.17.3 started cluster-ops and the native diff included its untracked workspace file.');
} finally {
  await client.close();
  if (process.platform === 'win32') {
    // Windows does not forward the daemon's termination signal to its OMP child.
    Bun.spawnSync(['taskkill.exe', '/PID', String(daemon.pid), '/T', '/F'], { stdout: 'ignore', stderr: 'ignore' });
  } else {
    daemon.kill();
  }
  await daemon.exited;
  rmSync(root, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
}
