// Real OMP + local Paseo, offline Chat Completions. No paid inference or real keys.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { createConnection } from 'node:net';
import { createInterface } from 'node:readline';
import { once } from 'node:events';
import { createHash, randomUUID } from 'node:crypto';
import { readFile, writeFile, mkdir, symlink, rename, rm, readdir } from 'node:fs/promises';
import { spawn, execFile, execFileSync } from 'node:child_process';
import { promisify } from 'node:util';
import { setTimeout as delay } from 'node:timers/promises';
import { DaemonClient } from '/opt/worker-deps/node_modules/@getpaseo/client/dist/daemon-client.js';
import { connectLocalPaseo } from '/opt/agent-runtime/dist/paseo/client.js';

const restoring = process.argv.includes('--restore');
const marker = 'omp-context-321';
const databaseProbe = `
import { Database } from 'bun:sqlite';
for (const [name, relative] of [['agent', '/.omp/agent/agent.db'], ['history', '/.omp/agent/history.db'], ['stats', '/.omp/stats.db']]) {
  const path = process.env.HOME + relative;
  const db = new Database(path, { readwrite: true, create: process.argv[1] === 'seed' });
  db.exec('PRAGMA busy_timeout=1000');
  if (process.argv[1] === 'seed') {
    db.exec('PRAGMA journal_mode=WAL; CREATE TABLE IF NOT EXISTS omp321_retention (id INTEGER PRIMARY KEY, value TEXT NOT NULL)');
    db.query('INSERT OR REPLACE INTO omp321_retention (id, value) VALUES (1, ?)').run(name);
  } else if (db.query('SELECT value FROM omp321_retention WHERE id=1').get()?.value !== name) {
    throw new Error('Native SQLite retention mismatch: ' + path);
  }
  db.close();
}`;
const requests = [];
const syntheticBefore = `offline-before-${randomUUID()}`;
const syntheticAfter = `offline-after-${randomUUID()}`;
const server = createServer(async (req, res) => {
  if (req.method !== 'POST') { res.writeHead(404); res.end(); return; }
  let bytes = ''; for await (const chunk of req) bytes += chunk;
  const body = JSON.parse(bytes);
  requests.push({ path: req.url, authorization: req.headers.authorization, body });
  res.writeHead(200, { 'content-type': 'text/event-stream' });
  const chunk = (delta, finish_reason = null) => res.write(`data: ${JSON.stringify({ id: 'offline321', object: 'chat.completion.chunk', created: 1, model: body.model, choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
  chunk({ role: 'assistant', content: marker }); chunk({}, 'stop'); res.end('data: [DONE]\n\n');
});
server.listen(47123, '127.0.0.1'); await once(server, 'listening');
const projection = '/tmp/omp-projection-source';
async function project(stage, key) {
  const revision = `revision-${randomUUID()}`;
  await mkdir(`${projection}/${revision}`);
  const config = { setupVersion: 2, extendedContext: true, enabledModels: ['offline/before', 'offline/after'], modelRoles: { default: 'offline/before' } };
  const model = (id) => ({ id, name: id, reasoning: false, input: ['text'], contextWindow: 400000, maxTokens: 16384, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } });
  const models = { providers: { offline: { api: 'openai-completions', baseUrl: `http://127.0.0.1:47123/${stage}`, apiKey: key, models: [model('before'), model('after')] } } };
  await writeFile(`${projection}/${revision}/config.yml`, JSON.stringify(config));
  await writeFile(`${projection}/${revision}/models.yml`, JSON.stringify(models));
  await symlink(revision, `${projection}/.data-next`); await rename(`${projection}/.data-next`, `${projection}/.data`);
}
async function apply() {
  const socket = createConnection(4600, '127.0.0.1'); await once(socket, 'connect');
  const lines = createInterface({ input: socket })[Symbol.asyncIterator]();
  const rpc = async (id, method, params) => {
    socket.write(JSON.stringify({ id, method, params }) + '\n');
    const line = await lines.next(); const frame = JSON.parse(line.value);
    assert.equal(frame.id, id); assert.equal(frame.error, undefined); return frame.result;
  };
  try {
    await rpc(1, 'hello', { protocolVersion: 4, token: await readFile(process.env.IPC_TOKEN_FILE, 'utf8') });
    return await rpc(2, 'agent/refresh-omp-config', {
      configSHA256: createHash('sha256').update(await readFile('/etc/omp-config/config.yml')).digest('hex'),
      modelsSHA256: createHash('sha256').update(await readFile('/etc/omp-config/models.yml')).digest('hex'),
    });
  } finally { socket.destroy(); }
}
async function nativePids() {
  const result = new Map();
  for (const pid of await readdir('/proc')) {
    if (!/^\d+$/.test(pid)) continue;
    try {
      const cmd = await readFile(`/proc/${pid}/cmdline`, 'utf8');
      const argv = cmd.split('\0');
      if ((argv[0].endsWith('/codex') && argv.includes('app-server')) || cmd.includes('coding-agent') || cmd.startsWith('omp\0')) result.set(pid, cmd);
    } catch { /* process exited */ }
  }
  return result;
}
const client = restoring ? undefined : await connectLocalPaseo();
const smokeStarted = Date.now();
const ids = [];
let remoteProcess;
let remote;
let remoteHome;
async function turn(id, text) {
  await client.sendMessage(id, text);
  const result = await client.waitForFinish(id, 45_000);
  assert.equal(result.status, 'idle', `OMP native turn did not finish: ${result.status}`);
}
try {
  await project(restoring ? 'restored' : 'before', syntheticBefore);
  if (restoring) {
    const saved = JSON.parse(await readFile('/var/lib/omp-state/smoke-session.json', 'utf8'));
    const completion = promisify(execFile)('omp', ['--print', '--session', saved.sessionFile, '--model', 'offline/after', 'Recall the previous marker.'], { encoding: 'utf8', timeout: 60_000 });
    completion.child.stdin.end();
    const { stdout: output } = await completion;
    assert.match(output, /omp-context-321/);
    assert.ok(requests.length > 0);
    assert.match(JSON.stringify(requests.at(-1).body.messages), /omp-context-321/);
    assert.equal(requests.at(-1).path, '/restored/chat/completions');
    assert.equal(await readFile('/root/.omp/agent/blobs/smoke-attachment', 'utf8'), 'attachment-321');
    assert.equal(await readFile('/root/.omp/agent/memories/smoke-memory', 'utf8'), 'memory-321');
    await promisify(execFile)('bun', ['-e', databaseProbe, 'verify']);
    console.log('OMP restored in a new container: real CLI context; custom SQLite probe rows and attachment/memory markers retained.');
  } else {
    const empty = await apply();
    assert.deepEqual(empty.sessions, []); assert.equal(empty.file.status, 'succeeded');
    const discovered = await client.listProviderModels('omp', { cwd: '/workspace' });
    assert.ok(!discovered.error, 'native OMP model discovery must succeed');
    assert.ok(discovered.models.some((model) => model.id === 'offline/before'));
    assert.ok(empty.directories.every((d) => d.status === 'succeeded'));
    console.log(`OMP phase: discovery ${((Date.now() - smokeStarted) / 1000).toFixed(1)}s`);
    const root = `/workspace/omp-native-${randomUUID()}`;
    const create = async (name, extra = {}) => {
      const cwd = `${root}/${name}`; await mkdir(cwd, { recursive: true });
      const agent = await client.createAgent({ provider: 'omp', cwd, model: 'offline/before', ...extra }); ids.push(agent.id); return agent;
    };
    const [a, b] = await Promise.all([create('a'), create('b')]);
    const [child, archived, background] = await Promise.all([
      create('child', { labels: { 'paseo.parent-agent-id': a.id } }),
      create('archived'),
      create('background', { background: true }),
    ]);
    await client.archiveAgent(archived.id);
    const codex = await client.createAgent({ provider: 'codex', cwd: '/workspace', model: 'new-model' }); ids.push(codex.id);
    await Promise.all([turn(a.id, `Remember ${marker}.`), turn(b.id, 'Second cwd.')]);
    console.log(`OMP phase: initial sessions ${((Date.now() - smokeStarted) / 1000).toFixed(1)}s`);
    assert.equal(requests[0].path, '/before/chat/completions');
    assert.equal(requests[0].authorization, `Bearer ${syntheticBefore}`);
    const beforePids = await nativePids();
    // Independent daemon/host: direct local refresh must never enumerate or reload it.
    remoteHome = `/tmp/omp-other-host-${randomUUID()}`;
    await mkdir(`${remoteHome}/.omp/agent`, { recursive: true });
    await symlink('/etc/omp-config/config.yml', `${remoteHome}/.omp/agent/config.yml`);
    await symlink('/etc/omp-config/models.yml', `${remoteHome}/.omp/agent/models.yml`);
    const remoteEnv = { ...process.env, HOME: remoteHome, PASEO_HOME: `${remoteHome}/.paseo`, PASEO_LISTEN: '127.0.0.1:6768', OMP_DAEMON_IDLE_EXIT_GRACE_MS: '1' };
    execFileSync('node', ['--input-type=module', '-e', "import {loadOrCreateDaemonKeyPair} from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js'; await loadOrCreateDaemonKeyPair(process.argv[1]);", remoteEnv.PASEO_HOME], { env: remoteEnv, stdio: 'pipe' });
    await writeFile(`${remoteEnv.PASEO_HOME}/config.json`, JSON.stringify({ version: 1, agents: { providers: { omp: { enabled: true } } } }));
    remoteProcess = spawn('node', ['/opt/worker-deps/node_modules/@getpaseo/server/dist/scripts/supervisor-entrypoint.js', '--no-relay', '--no-inject-mcp', '--no-web-ui'], { env: remoteEnv, stdio: 'ignore' });
    for (let attempt = 0; attempt < 60; attempt++) {
      const candidate = new DaemonClient({ url: 'ws://127.0.0.1:6768/ws', clientId: randomUUID(), clientType: 'cli', password: process.env.PASEO_PASSWORD, reconnect: { enabled: false }, connectTimeoutMs: 500, logger: { debug() {}, info() {}, warn() {}, error() {} } });
      try { await candidate.connect(); remote = candidate; break; } catch { await candidate.close(); await delay(500); }
    }
    assert.ok(remote, 'second daemon did not start');
    const other = await remote.createAgent({ provider: 'omp', cwd: '/workspace', model: 'offline/before' });
    await remote.sendMessage(other.id, 'Other host marker.');
    assert.equal((await remote.waitForFinish(other.id, 45_000)).status, 'idle');
    console.log(`OMP phase: independent daemon ${((Date.now() - smokeStarted) / 1000).toFixed(1)}s`);
    // The worker fixture seeded newer inactive non-target records before daemon startup.
    console.time('OMP probe: first discovery page');
    const firstPage = await client.fetchAgents({
      includeBackground: false, filter: { includeArchived: false, includeBackground: false },
      sort: [{ key: 'created_at', direction: 'desc' }], page: { limit: 200 },
    });
    console.timeEnd('OMP probe: first discovery page');
    assert.ok(firstPage.pageInfo.hasMore, 'real daemon fixture must span multiple pages');
    assert.ok(!firstPage.entries.some(({ agent }) => agent.id === a.id || agent.id === b.id));
    const missing = await create('missing-cwd');
    await rm(missing.cwd, { recursive: true });
    await project('after', syntheticAfter);
    console.time('OMP probe: apply projected config');
    const result = await apply();
    console.timeEnd('OMP probe: apply projected config');
    assert.equal(result.file.status, 'succeeded');
    assert.equal(result.discovery.status, 'succeeded');
    console.log(`OMP phase: applied ${((Date.now() - smokeStarted) / 1000).toFixed(1)}s`);
    assert.deepEqual(new Set(result.sessions.map((s) => s.agentId)), new Set([a.id, b.id, missing.id]));
    for (const id of [a.id, b.id]) {
      const target = result.sessions.find((s) => s.agentId === id);
      assert.equal(target.status, 'failed');
      assert.equal(target.reason, 'protected-refresh-unavailable');
    }
    assert.equal(result.sessions.find((s) => s.agentId === missing.id).status, 'skipped');
    assert.deepEqual(new Set(result.directories.map((d) => d.cwd)), new Set(['/workspace', a.cwd, b.cwd, missing.cwd]));
    assert.notEqual(result.directories.find((d) => d.cwd === missing.cwd).status, 'succeeded');
    assert.ok((await client.fetchAgent({ agentId: archived.id })).agent.archivedAt);
    assert.equal((await client.fetchAgent({ agentId: a.id })).agent.model, 'offline/before');
    // A user refresh on 0.17.4 can adopt the new config after WorkerOps reported rejection.
    console.time('OMP probe: explicit refresh and model turn');
    await client.refreshAgent(a.id);
    await client.refreshAgent(b.id);
    await client.setAgentModel(a.id, 'offline/after');
    await turn(a.id, 'Recall the marker.');
    console.timeEnd('OMP probe: explicit refresh and model turn');
    const latest = requests.at(-1);
    assert.equal(latest.path, '/after/chat/completions');
    assert.equal(latest.authorization, `Bearer ${syntheticAfter}`);
    assert.equal(latest.body.model, 'after');
    assert.match(JSON.stringify(latest.body.messages), /omp-context-321/);
    await remote.sendMessage(other.id, 'Other host must retain its old active connection.');
    assert.equal((await remote.waitForFinish(other.id, 45_000)).status, 'idle');
    assert.equal(requests.at(-1).authorization, `Bearer ${syntheticBefore}`);
    const afterPids = await nativePids();
    const codexPids = [...beforePids].filter(([, cmd]) => cmd.includes('app-server')).map(([pid]) => pid);
    assert.ok(codexPids.length > 0 && codexPids.every((pid) => afterPids.has(pid)), 'OMP apply changed a Codex app-server');
    await remote.deleteAgent(other.id);
    const agent = (await client.fetchAgent({ agentId: a.id })).agent;
    const sessions = [];
    async function collect(dir) {
      for (const entry of await readdir(dir, { withFileTypes: true })) {
        const file = `${dir}/${entry.name}`;
        if (entry.isDirectory()) await collect(file);
        else if (entry.name.endsWith('.jsonl') && (await readFile(file, 'utf8')).includes(marker)) sessions.push(file);
      }
    }
    await collect('/var/lib/omp-state/sessions');
    assert.ok(sessions.length > 0, 'no persisted OMP native session');
    await writeFile('/var/lib/omp-state/smoke-session.json', JSON.stringify({ sessionFile: sessions[0], agentId: agent.id }));
    await writeFile(`${process.env.HOME}/.omp/agent/blobs/smoke-attachment`, 'attachment-321');
    await writeFile(`${process.env.HOME}/.omp/agent/memories/smoke-memory`, 'memory-321');
    await promisify(execFile)('bun', ['-e', databaseProbe, 'seed']);
    const nativeFiles = await readdir(`${process.env.HOME}/.omp/agent`);
    const escaped = nativeFiles.filter((name) => /^(agent|history)\.db-(wal|shm)$/.test(name));
    assert.deepEqual(escaped, [], 'retained SQLite sidecars must stay beside their canonical DB, not caches');
    assert.deepEqual((await readdir(`${process.env.HOME}/.omp`)).filter((name) => /^stats\.db-(wal|shm)$/.test(name)), []);
    console.log('OMP native smoke passed: protected refresh rejected on 0.17.4, explicit refresh adopted key/URL/model with retained history, paginated discovery and other-host isolation.');
  }
} finally {
  // Keep OMP session a for the separate-container recovery check; deleting agents can remove native files.
  if (client) await client.close();
  if (remote) await remote.close();
  if (remoteProcess) { remoteProcess.kill('SIGTERM'); await once(remoteProcess, 'exit'); }
  if (remoteHome) await rm(remoteHome, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  server.closeAllConnections();
  const { promise, resolve } = Promise.withResolvers();
  server.close(resolve);
  await promise;
}
