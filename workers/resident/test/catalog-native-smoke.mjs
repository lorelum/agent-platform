// Offline integration: real Paseo + Codex, legal Responses SSE, no model credentials.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { createConnection } from 'node:net';
import { createInterface } from 'node:readline';
import { once } from 'node:events';
import { createHash } from 'node:crypto';
import { readFile, writeFile, mkdir, mkdtemp, rm, readdir } from 'node:fs/promises';
import { connectLocalPaseo } from '/opt/agent-runtime/dist/paseo/client.js';

const requests = [];
const server = createServer(async (req, res) => {
  let body = ''; for await (const chunk of req) body += chunk;
  const request = JSON.parse(body);
  requests.push({ path: req.url, body: request });
  if (request.model === 'unavailable-model') {
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ error: { message: 'model unavailable', type: 'invalid_request_error', code: 'model_not_found' } }));
    return;
  }
  const id = `resp_${requests.length}`, messageId = `msg_${requests.length}`;
  const text = requests.length === 1 ? 'Context marker: catalog-context-322.' : 'Context retained.';
  const item = { id: messageId, type: 'message', role: 'assistant', status: 'completed', content: [{ type: 'output_text', text, annotations: [] }] };
  const response = { id, object: 'response', created_at: 1, status: 'in_progress', model: request.model, output: [] };
  res.writeHead(200, { 'content-type': 'text/event-stream' });
  let seq = 0;
  const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: seq++, ...data })}\n\n`);
  event('response.created', { response });
  event('response.output_item.added', { output_index: 0, item: { ...item, status: 'in_progress', content: [] } });
  event('response.content_part.added', { item_id: messageId, output_index: 0, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } });
  event('response.output_text.delta', { item_id: messageId, output_index: 0, content_index: 0, delta: text });
  event('response.output_text.done', { item_id: messageId, output_index: 0, content_index: 0, text });
  event('response.content_part.done', { item_id: messageId, output_index: 0, content_index: 0, part: item.content[0] });
  event('response.output_item.done', { output_index: 0, item });
  event('response.completed', { response: { ...response, status: 'completed', output: [item], usage: { input_tokens: 10, output_tokens: 5, total_tokens: 15 } } });
  res.end();
});
server.listen(0, '127.0.0.1'); await once(server, 'listening');
const port = server.address().port;
const dir = await mkdtemp('/tmp/catalog-native-');
const configPath = `${process.env.HOME}/.codex/config.toml`;
const catalogPath = '/etc/codex-config/model-catalog.json';
const config = (path) => `model = "ap275-smoke-after"\nmodel_provider = "offline"\nmodel_catalog_json = "${catalogPath}"\napproval_policy = "never"\nsandbox_mode = "danger-full-access"\n[model_providers.offline]\nname = "Offline smoke"\nbase_url = "http://127.0.0.1:${port}/${path}"\nwire_api = "responses"\nrequires_openai_auth = false\n`;
await writeFile(configPath, config('before'));
const client = await connectLocalPaseo();
const ids = [];
async function create(name, extra = {}) {
  const cwd = `${dir}/${name}`; await mkdir(cwd);
  const agent = await client.createAgent({ provider: 'codex', cwd, model: 'ap275-smoke-after', ...extra });
  const owned = [...(await codexAppServers(agent.id)).values()];
  assert.equal(owned.length, 1, `expected one native Codex app-server for ${agent.id}; found ${JSON.stringify(owned)}`);
  ids.push(agent.id); return { ...agent, pid: owned[0].pid };
}
async function turn(agentId, text) {
  await client.sendMessage(agentId, text);
  const result = await client.waitForFinish(agentId, 30_000);
  assert.equal(result.status, 'idle', `native turn status: ${result.status}`);
}
async function codexAppServers(agentId) {
  const matched = new Map();
  for (const name of await readdir('/proc')) {
    if (!/^\d+$/.test(name)) continue;
    try {
      const argv = (await readFile(`/proc/${name}/cmdline`, 'utf8')).split('\0').filter(Boolean);
      if (!argv[0]?.endsWith('/codex') || !argv.includes('app-server')) continue;
      if (agentId) {
        const env = (await readFile(`/proc/${name}/environ`, 'utf8')).split('\0');
        if (!env.includes(`PASEO_AGENT_ID=${agentId}`)) continue;
      }
      const status = await readFile(`/proc/${name}/status`, 'utf8');
      const ppid = status.match(/^PPid:\s+(\d+)/m)?.[1] ?? '';
      const state = status.match(/^State:\s+(.+)/m)?.[1] ?? '';
      matched.set(name, { pid: name, ppid, state, argv });
    } catch { /* exited process */ }
  }
  // Ignore transient child processes caught in Linux's fork()->execve() window
  // (for example Codex spawning background git subprocesses) whose PPid is already
  // a matched app-server, while still failing if Paseo launches two app-servers.
  const roots = new Map();
  for (const [pid, info] of matched) {
    if (!matched.has(info.ppid)) roots.set(pid, info);
  }
  return roots;
}
async function pids(agentId) {
  return new Set((await codexAppServers(agentId)).keys());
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
    return await rpc(2, 'agent/refresh-codex-catalog', { catalogSHA256: createHash('sha256').update(await readFile(catalogPath)).digest('hex') });
  } finally { socket.destroy(); }
}
try {
  const a = await create('target-a');
  const b = await create('target-b');
  const child = await create('child', { labels: { 'paseo.parent-agent-id': a.id } });
  const archived = await create('archived'); await client.archiveAgent(archived.id);
  const background = await create('background', { background: true });
  await turn(a.id, 'Remember catalog-context-322.');
  assert.equal(requests[0].path, '/before/responses');
  const document = JSON.parse(await readFile(catalogPath, 'utf8'));
  document.models.push({ ...document.models[0], slug: 'new-model', display_name: 'New model' });
  await writeFile(catalogPath, JSON.stringify(document));
  await writeFile(configPath, config('after'));
  const result = await apply();
  assert.equal(result.file.status, 'succeeded');
  assert.equal(result.discovery.status, 'succeeded');
  assert.deepEqual(new Set(result.sessions.map((s) => s.agentId)), new Set([a.id, b.id]));
  const beforeExplicitRefresh = await pids();
  for (const agent of [a, b]) {
    const target = result.sessions.find((s) => s.agentId === agent.id);
    assert.equal(target.status, 'failed');
    assert.equal(target.reason, 'protected-refresh-unavailable');
    assert.ok(beforeExplicitRefresh.has(agent.pid), 'unsupported refresh stopped the native process');
  }
  assert.deepEqual(new Set(result.directories.map((d) => d.cwd)), new Set(['/workspace', a.cwd, b.cwd]));
  assert.ok(result.directories.every((d) => d.status === 'succeeded'));
  // The pinned standalone daemon supports explicit user refresh. Exercise it independently
  // of the WorkerOps receipt, including failure to resume an unused native thread.
  await client.refreshAgent(a.id);
  await assert.rejects(client.refreshAgent(b.id));
  const remaining = await pids();
  assert.ok(!remaining.has(a.pid), 'target app-server was not replaced');
  assert.ok(!remaining.has(b.pid), 'second cwd app-server was not replaced');
  assert.ok(remaining.has(child.pid), 'child app-server changed');
  assert.ok(remaining.has(background.pid), 'background app-server changed');
  assert.ok((await client.fetchAgent({ agentId: archived.id })).agent.archivedAt);
  assert.equal((await client.fetchAgent({ agentId: a.id })).agent.model, 'ap275-smoke-after');
  await client.setAgentModel(a.id, 'new-model');
  await turn(a.id, 'Recall the context marker.');
  const last = requests.at(-1);
  assert.equal(last.path, '/after/responses');
  assert.equal(last.body.model, 'new-model');
  assert.match(JSON.stringify(last.body.input), /catalog-context-322/);
  await client.setAgentModel(a.id, 'unavailable-model');
  await client.sendMessage(a.id, 'This model must fail without fallback.');
  const failed = await client.waitForFinish(a.id, 30_000);
  assert.equal(failed.status, 'error');
  assert.equal((await client.fetchAgent({ agentId: a.id })).agent.model, 'unavailable-model');
  assert.equal(requests.at(-1).body.model, 'unavailable-model');
  console.log('Native smoke passed: protected refresh rejected on 0.17.4, explicit refresh adopted model/provider with retained history, excluded PIDs stable, model failure surfaced.');
} finally {
  for (const id of ids) { try { await client.deleteAgent(id); } catch { /* enclosing disposable container is removed */ } }
  await client.close();
  server.closeAllConnections(); server.close();
  await rm(dir, { recursive: true, force: true });
}
