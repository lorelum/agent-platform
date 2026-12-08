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
      resolve({ status: res.statusCode, headers: res.headers, body: res.headers['content-type'] === 'application/json' ? JSON.parse(text) : text });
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
const firstInteractive = 'Remember the fact: aurora is green';
const steerText = 'Also note @/etc/omp-config/note.txt as literal text';
const followUp = 'Recall the fact';
const waitForCancel = 'Hold this run until it is interrupted';
const interactiveRequests = [];
const { promise: releaseInteractive, resolve: finishInteractive } = Promise.withResolvers();
const { promise: releaseCancel, resolve: finishCancel } = Promise.withResolvers();
const model = createServer(async (req, res) => {
  let text = '';
  for await (const chunk of req) text += chunk;
  const body = JSON.parse(text);
  const messages = JSON.stringify(body.messages);
  const lastUser = body.messages.findLast(message => message.role === 'user');
  const reportLabel = /ap-save-report-([a-z]+)/.exec(JSON.stringify(lastUser))?.[1];
  if (reportLabel) {
    const callId = `call_${reportLabel}`;
    const toolResponse = body.messages.find(message => message.role === 'tool' && message.tool_call_id === callId);
    if (!toolResponse || body.tools) assert.deepEqual(body.tools.map(tool => tool.function.name), ['save_report']);
    if (!toolResponse && reportLabel === 'ask') {
      assert.deepEqual(body.tool_choice, { type: 'function', function: { name: 'save_report' } });
      assert.ok(!JSON.stringify(lastUser.content).includes('/tool:'));
    }
    const deltas = toolResponse
      ? [[{ role: 'assistant', content: `Model saw: ${toolResponse.content}` }, 'stop']]
      : [[{ role: 'assistant', tool_calls: [{ index: 0, id: callId, type: 'function', function: {
          name: 'save_report', arguments: JSON.stringify({ name: '报告.md', markdown: `# ${reportLabel}\n你好\n` }),
        } }] }, null], [{}, 'tool_calls']];
    res.writeHead(200, { 'content-type': 'text/event-stream' });
    for (const [delta, reason] of deltas) {
      res.write(`data: ${JSON.stringify({ id: 'fixture-report', object: 'chat.completion.chunk', created: 1,
        model: body.model, choices: [{ index: 0, delta, finish_reason: reason }] })}\n\n`);
    }
    res.end('data: [DONE]\n\n');
    return;
  }
  if (messages.includes(firstInteractive) || messages.includes(waitForCancel)) {
    interactiveRequests.push(messages);
    res.writeHead(200, { 'content-type': 'text/event-stream' });
    const send = (delta, reason = null) => res.write(`data: ${JSON.stringify({
      id: 'interactive', object: 'chat.completion.chunk', created: 1, model: body.model,
      choices: [{ index: 0, delta, finish_reason: reason }],
    })}\n\n`);
    const lastInput = [...body.messages].reverse().find(message => message.role === 'user');
    const lastText = JSON.stringify(lastInput);
    send({ role: 'assistant', content: 'same output' });
    if (lastText.includes(waitForCancel)) await releaseCancel;
    else if (lastText.includes(firstInteractive)) await releaseInteractive;
    if (res.destroyed) return;
    send({ content: ' done' });
    send({}, 'stop');
    res.end('data: [DONE]\n\n');
    return;
  }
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

async function until(check, { timeout = 20_000, awaiting = 'Agent Run observation' } = {}) {
  const deadline = performance.now() + timeout;
  do {
    const result = await check();
    if (result) return result;
    await delay(100);
  } while (performance.now() < deadline);
  throw new Error(`timed out awaiting ${awaiting}`);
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
    const dir = `/var/lib/omp-state/agent-runs/conversations/${manifest.conversationId}`;
    assert.deepEqual(await readdir(`${dir}/work`), []);
    const history = (await readdir(`${dir}/history`)).filter(name => name.endsWith('.jsonl'));
    assert.equal(history.length, 1);
    const bytes = await readFile(`${dir}/history/${history[0]}`, 'utf8');
    assert.ok(bytes.includes(manifest.input));
    assert.ok(!bytes.includes(canary), 'business input expanded a file into SDK history');
    assert.ok(!bytes.includes(other));
  }
  const first = { ...manifests[0], runId: randomUUID(), conversationId: randomUUID(), input: firstInteractive };
  const control = (manifest, body, options) => call('POST', path(manifest.runId) + '/control', {
    ...options, body: { conversationId: manifest.conversationId, ...body },
  });
  const observe = async manifest => (await call('GET', path(manifest.runId))).body;
  const terminal = manifest => until(async () => {
    const obs = await observe(manifest);
    return ['succeeded', 'cancelled', 'failed', 'unknown'].includes(obs.status) && obs;
  });
  async function pendingReport(manifest) {
    const inspect = async () => {
      const obs = await observe(manifest);
      assert.ok(['starting', 'running'].includes(obs.status),
        `Run ${manifest.runId} exited before report approval: ${obs.status} ${obs.failure ?? ''}`);
      return obs;
    };
    // CI can spend the original observation window before the SDK sends ready.
    // Once ready, keep the normal deadline for the offline model and approval event.
    await until(async () => (await inspect()).status === 'running',
      { timeout: 45_000, awaiting: `Run ${manifest.runId} SDK readiness` });
    return until(async () => (await inspect()).events?.find(event =>
      event.type === 'permission' && event.toolName === 'save_report' && event.status === 'pending'),
    { awaiting: `Run ${manifest.runId} pending report approval after SDK readiness` });
  }
  assert.equal((await call('POST', path(first.runId), { body: first })).status, 202);
  const partial = await until(async () => {
    const obs = await observe(first);
    return obs.status === 'running' && obs.events?.find(event => event.text === 'same output');
  });
  const steer = { action: 'steer', messageId: randomUUID(), input: steerText };
  await control(first, steer, { disconnect: true });
  assert.equal((await control(first, steer)).status, 204);
  assert.equal((await control(first, { ...steer, input: 'changed' })).status, 409);
  assert.equal((await control(first, {
    action: 'permission', messageId: randomUUID(), callId: 'missing', decision: 'allow',
  })).status, 409);
  finishInteractive();
  const firstDone = await terminal(first);
  assert.equal(firstDone.status, 'succeeded', JSON.stringify(firstDone));
  assert.equal(interactiveRequests.filter(messages => messages.includes(steerText)).length, 1);
  assert.ok(interactiveRequests.every(messages => !messages.includes(canary)));
  const replay = (await call('GET', `${path(first.runId)}?after=${partial.seq}`)).body;
  assert.ok(replay.events.every(event => event.seq > partial.seq));
  assert.ok(replay.events.some(event => event.id === partial.id && event.text === 'same output done'));
  assert.equal(replay.events.filter(event => event.id === steer.messageId).length, 1);
  const repeats = firstDone.events.filter(event => event.type === 'assistant' && event.text === 'same output done');
  assert.equal(new Set(repeats.map(event => event.id)).size, 2);
  const usage = repeats.at(-1).usage;
  assert.ok(usage.contextWindowUsedTokens > 0);
  assert.ok(usage.contextWindowMaxTokens >= usage.contextWindowUsedTokens);

  const second = { ...first, runId: randomUUID(), previousRunId: first.runId, input: followUp };
  assert.equal((await call('POST', path(second.runId), { body: second })).status, 202);
  assert.equal((await control(first, { action: 'cancel', messageId: randomUUID() })).status, 409);
  const secondDone = await terminal(second);
  assert.equal(secondDone.status, 'succeeded', JSON.stringify(secondDone));
  const nextRequest = interactiveRequests.find(messages => messages.includes(followUp));
  assert.ok(nextRequest?.includes(firstInteractive), 'R2 did not restore R1 SDK history');

  const compact = { ...second, runId: randomUUID(), previousRunId: second.runId, input: '/compact' };
  assert.equal((await call('POST', path(compact.runId), { body: compact })).status, 202);
  const compactDone = await terminal(compact);
  assert.equal(compactDone.status, 'succeeded', JSON.stringify(compactDone));
  assert.equal(compactDone.report, 'Nothing to compact.');
  assert.ok(interactiveRequests.every(messages => !messages.includes('/compact')));

  const third = { ...first, runId: randomUUID(), previousRunId: compact.runId, input: waitForCancel };
  assert.equal((await call('POST', path(third.runId), { body: third })).status, 202);
  await until(() => interactiveRequests.find(messages => messages.includes(waitForCancel)));
  const cancel = { action: 'cancel', messageId: randomUUID() };
  assert.equal((await control(third, cancel)).status, 204);
  const cancelled = await terminal(third);
  assert.equal(cancelled.status, 'cancelled', JSON.stringify(cancelled));
  assert.equal((await control(third, cancel)).status, 204);
  assert.equal((await control(third, { ...steer, messageId: randomUUID() })).status, 409);
  console.log('Agent Run fixture verified TLS roles, disconnected requests, literal steering at the model, replay item identity, SDK history resume and confirmed interruption');

  assert.equal((await call('HEAD', path(first.runId))).headers['x-ap-save-report'], '1');
  const reportRun = (label, policy, mode, cid = randomUUID(), previousRunId) => ({
    ...first, runId: randomUUID(), conversationId: cid, previousRunId, input: `ap-save-report-${label}`,
    tools: ['save_report'], toolPolicies: { save_report: policy }, mode, volumeUid: 'fixture-volume',
  });
  const assertReportTool = (obs, id, finalStatus) => {
    const lifecycle = obs.events.filter(event => event.type === 'tool')
      .map(({ runId, seq, ...event }) => event);
    assert.deepEqual(lifecycle, ['running', finalStatus].map(status =>
      ({ type: 'tool', id, toolName: 'save_report', status })));
  };
  const runReports = async (m, expectedBytes) => {
    const done = await terminal(m);
    assert.equal(done.status, 'succeeded', JSON.stringify(done));
    const query = new URLSearchParams({ conversationId: m.conversationId, volumeUid: m.volumeUid });
    const route = `${path(m.runId)}/artifacts`;
    const recovered = await call('GET', `${route}?${query}`);
    assert.equal(recovered.status, 200);
    if (expectedBytes === null) {
      assert.deepEqual(recovered.body, []);
      assert.equal(done.artifacts, undefined);
      return done;
    }
    const [a] = recovered.body;
    assert.deepEqual(recovered.body, done.artifacts);
    assert.equal(a.name, '报告.md');
    assert.equal(a.size, Buffer.byteLength(expectedBytes));
    assert.equal(a.sha256, createHash('sha256').update(expectedBytes).digest('hex'));
    const file = await call('GET', `${route}/${a.artifactId}?${query}`);
    assert.equal(file.status, 200);
    assert.equal(file.body, expectedBytes);
    return done;
  };
  const allow = reportRun('allow', 'allow', 'unattended');
  await call('POST', path(allow.runId), { body: allow, disconnect: true });
  const attached = await runReports(allow, '# allow\n你好\n');
  assertReportTool(attached, 'call_allow', 'completed');
  const ask = reportRun('ask', 'ask', 'interactive', allow.conversationId, allow.runId);
  ask.input = `/tool:save_report ${ask.input}`;
  assert.equal((await call('POST', path(ask.runId), { body: ask })).status, 202);
  const pending = await pendingReport(ask);
  assert.equal(pending.id, 'call_ask');
  assert.equal(pending.input.name, '报告.md');
  const approve = { action: 'permission', messageId: randomUUID(), callId: pending.id, decision: 'allow' };
  assert.equal((await control(ask, approve)).status, 204);
  assert.equal((await control(ask, approve)).status, 204);
  assert.equal((await control(ask, { ...approve, decision: 'deny' })).status, 409);
  const approved = await runReports(ask, '# ask\n你好\n');
  assertReportTool(approved, pending.id, 'completed');
  assert.ok(approved.events.some(event => event.id === pending.id && event.output?.decision === 'allow'));
  assert.notEqual(approved.artifacts[0].artifactId, attached.artifacts[0].artifactId);
  for (const [label, policy, reason] of [['deny', 'deny', 'policy_denied'], ['unattended', 'ask', 'unattended_approval_required']]) {
    const blocked = reportRun(label, policy, 'unattended');
    assert.equal((await call('POST', path(blocked.runId), { body: blocked })).status, 202);
    const denied = await runReports(blocked, null);
    assertReportTool(denied, `call_${label}`, 'failed');
    assert.ok(denied.report.includes(reason), denied.report);
  }
  console.log('save_report fixture verified the SDK tool set, same-name original bytes, recoverable Worker index and one authoritative approval');

  const draining = reportRun('drain', 'ask', 'interactive');
  assert.equal((await call('POST', path(draining.runId), { body: draining })).status, 202);
  const drainingCall = await pendingReport(draining);
  assert.equal(drainingCall.id, 'call_drain');
  assert.equal((await call('POST', path('_drain'))).status, 204);
  assert.equal((await call('POST', path('_drain'))).status, 204);
  assert.equal((await control(draining, { ...approve, callId: drainingCall.id })).status, 409);
  const drained = await terminal(draining);
  assert.equal(drained.status, 'cancelled', JSON.stringify(drained));
  assert.equal(drained.artifacts, undefined);
  assert.ok(drained.events.some(event => event.id === drainingCall.id && event.output?.reason === 'release'));
  const late = reportRun('late', 'allow', 'unattended');
  const refused = await call('POST', path(late.runId), { body: late });
  assert.equal(refused.status, 429);
  assert.equal(refused.headers['x-ap-run-unclaimed'], '1');
  assert.equal((await call('GET', path(late.runId))).status, 404);
  console.log('Run drain fixture verified one Pod fence, pending revocation, zero attached files and no late claim');
} finally {
  finish();
  finishInteractive();
  finishCancel();
  model.closeAllConnections();
  model.close();
}
