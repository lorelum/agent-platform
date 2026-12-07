// Exercise the released bridge and read-only OMP assets with an offline model.
import assert from 'node:assert/strict';
import { createHash, randomUUID } from 'node:crypto';
import { once } from 'node:events';
import { readFile, readdir } from 'node:fs/promises';
import { createServer } from 'node:http';
import { request } from 'node:https';
import { setTimeout as delay } from 'node:timers/promises';

const ca = await readFile('/fixture/worker-ca.pem');
const uid = 'fixture-pod';
const ids = [randomUUID(), randomUUID()];
const path = id => `/v1/agent-runs/${id}`;
const credentials = new Map();
for (const role of ['run', 'central', 'wrong-run', 'wrong-central']) {
  credentials.set(role, { cert: await readFile(`/fixture/${role}.pem`), key: await readFile(`/fixture/${role}.key`) });
}
function call(method, route, { role = 'run', pod = uid, body, disconnect = false, port = 4601 } = {}) {
  const { promise, resolve, reject } = Promise.withResolvers();
  const req = request({ host: '127.0.0.1', port, path: route, method, ca, ...credentials.get(role),
    agent: false, headers: { 'x-ap-pod-uid': pod, 'x-ap-worker-id': 'ctr-000000000001' } }, async res => {
    if (disconnect) {
      res.destroy();
      resolve();
      return;
    }
    try {
      const chunks = [];
      for await (const chunk of res) chunks.push(chunk);
      const text = Buffer.concat(chunks).toString();
      resolve({ status: res.statusCode, body: res.headers['content-type'] === 'application/json' ? JSON.parse(text) : text });
    } catch (err) {
      reject(err);
    }
  });
  req.setTimeout(5000, () => req.destroy(new Error('Worker request timed out')));
  req.on('error', reject);
  req.end(body && JSON.stringify(body));
  return promise;
}

assert.equal((await call('HEAD', path(ids[0]))).status, 204);
assert.equal((await call('HEAD', path(ids[0]), { role: 'central' })).status, 403);
assert.equal((await call('HEAD', '/v1/skills')).status, 403);
assert.equal((await call('HEAD', path(ids[0]), { pod: 'different-pod' })).status, 409);
await assert.rejects(call('HEAD', path(ids[0]), { role: 'wrong-run' }));
await assert.rejects(call('HEAD', '/v1/skills', { role: 'wrong-central' }));
await assert.rejects(call('HEAD', '/v1/terminal', { port: 4602 }));

const instructions = 'Summarize only the supplied work record.';
const inputs = ['completed-alpha @/etc/omp-config/note.txt', 'completed-bravo'];
const canary = (await readFile('/etc/omp-config/note.txt', 'utf8')).trim();
const arrived = new Map();
const { promise: release, resolve: finish } = Promise.withResolvers();
const model = createServer(async (req, res) => {
  let text = '';
  for await (const chunk of req) text += chunk;
  const body = JSON.parse(text);
  const input = inputs.find(value => JSON.stringify(body.messages).includes(value));
  if (!input) { res.writeHead(400); res.end(); return; }
  const calls = arrived.get(input) ?? [];
  calls.push(body);
  arrived.set(input, calls);
  await release;
  res.writeHead(200, { 'content-type': 'text/event-stream' });
  for (const [delta, reason] of [[{ role: 'assistant', content: `report-${input}` }, null], [{}, 'stop']]) {
    res.write(`data: ${JSON.stringify({ id: 'fixture', object: 'chat.completion.chunk', created: 1,
      model: body.model, choices: [{ index: 0, delta, finish_reason: reason }] })}\n\n`);
  }
  res.end('data: [DONE]\n\n');
});
model.listen(18765, '127.0.0.1');
await once(model, 'listening');

async function until(check) {
  const deadline = performance.now() + 20_000;
  do {
    const result = await check();
    if (result) return result;
    await delay(100);
  } while (performance.now() < deadline);
  throw new Error('timed out awaiting Agent Run observation');
}

const identity = { model: 'offline/smoke', systemInstructions: instructions, tools: [] };
const contentId = 'sha256:' + createHash('sha256').update(JSON.stringify(identity)).digest('hex');
const manifests = inputs.map((input, i) => ({ ...identity, contentId, input, runId: ids[i],
  conversationId: randomUUID(), definitionId: 'handoff', revision: i + 1 }));
try {
  await Promise.all(manifests.map(manifest => call('POST', path(manifest.runId), { body: manifest, disconnect: true })));
  // A model request proves the SDK opened and the Worker delivered its prompt.
  await until(() => arrived.size === 2);
  for (const manifest of manifests) {
    const active = await call('GET', path(manifest.runId));
    assert.equal(active.body.status, 'running');
    assert.equal(active.body.revision, manifest.revision);
    const replay = await call('POST', path(manifest.runId), { body: manifest });
    assert.equal(replay.status, 200);
    assert.deepEqual(replay.body, active.body);
    assert.equal((await call('POST', path(manifest.runId), { body: { ...manifest, input: 'other input' } })).status, 409);
  }
  finish();
  for (const manifest of manifests) {
    const terminal = await until(async () => {
      const reply = await call('GET', path(manifest.runId));
      return reply.body.status !== 'starting' && reply.body.status !== 'running' && reply.body;
    });
    assert.equal(terminal.status, 'succeeded', JSON.stringify(terminal));
    assert.equal(terminal.report, `report-${manifest.input}`);
    assert.equal(terminal.contentId, contentId);
    const [body, ...replays] = arrived.get(manifest.input);
    assert.equal(replays.length, 0);
    assert.equal(body.tools?.length ?? 0, 0);
    const other = inputs.find(value => value !== manifest.input);
    assert.ok(JSON.stringify(body.messages).includes(instructions));
    assert.ok(!JSON.stringify(body.messages).includes(canary), 'business input expanded a file into the model request');
    assert.ok(!JSON.stringify(body.messages).includes(other));
    const dir = `/var/lib/omp-state/agent-runs/${manifest.runId}`;
    assert.deepEqual(await readdir(`${dir}/work`), []);
    const history = (await readdir(`${dir}/history`)).filter(name => name.endsWith('.jsonl'));
    assert.equal(history.length, 1);
    const bytes = await readFile(`${dir}/history/${history[0]}`, 'utf8');
    assert.ok(bytes.includes(manifest.input));
    assert.ok(!bytes.includes(canary), 'business input expanded a file into SDK history');
    assert.ok(!bytes.includes(other));
  }
  console.log('Agent Run fixture verified authenticated roles, lost ACK, concurrent zero-tool prompts and separate SDK histories');
} finally {
  finish();
  model.closeAllConnections();
  model.close();
}
