// Exercise the released bridge and read-only OMP assets with an offline model.
import assert from 'node:assert/strict';
import { createHash, randomUUID } from 'node:crypto';
import { once } from 'node:events';
import { readFile, readdir, readlink, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { request } from 'node:https';
import { setTimeout as delay } from 'node:timers/promises';

let scenario = 'TLS role checks and offline servers';
let scenarioStart = performance.now();
function nextScenario(next) {
  logTiming(scenario, scenarioStart);
  scenario = next;
  scenarioStart = performance.now();
}
function logTiming(label, started) {
  console.log(`Agent Run ${label}: ${((performance.now() - started) / 1000).toFixed(2)}s`);
}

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
const mcpSource = 'mcp-111111111111111111111111';
const managedSource = 'mcp-000000000000000000000492';
const managedLookup = 'mcp_000000000000000000000492_lookup';
const managedSearch = 'mcp_000000000000000000000492_search';
const modelMCPAskInput = 'profile-evidence-model-mcp-ask';
const lookupSchema = { type: 'object', properties: { label: { type: 'string' } }, required: ['label'] };
const profileCases = {
  'fixture-a': ['read'],
  'fixture-b': ['bash', 'save_report', managedLookup],
  'fixture-c': [],
  'fixture-d': [],
  'fixture-search': ['glob', 'grep', 'ast_grep'],
  'fixture-web': ['web_search', 'web_fetch'],
  'fixture-navigation': ['lsp'],
  'fixture-native-isolation': ['read', 'write', 'edit', 'bash', 'save_report'],
};
const profileSelections = {
  'fixture-a': { nativeTools: ['read'], skills: { 'daily-report': '' } },
  'fixture-b': { nativeTools: ['bash'], tools: ['save_report'], toolPolicies: { save_report: 'allow' },
    mcpTools: [{ sourceId: managedSource, toolName: 'lookup', policy: 'allow' }] },
  'fixture-c': {},
  'fixture-d': { skills: { 'handoff-summary': '' } },
  'fixture-search': { nativeTools: ['glob', 'grep', 'ast_grep'] },
  'fixture-web': { nativeTools: ['web_search', 'web_fetch'] },
  'fixture-navigation': { nativeTools: ['lsp'] },
  'fixture-native-isolation': { nativeTools: ['read', 'write', 'edit', 'bash'],
    tools: ['save_report'], toolPolicies: { save_report: 'allow' }, skills: { 'daily-report': '' } },
};
const profileRuns = new Map();
const deniedBashMarker = 'profile-c-denied-bash';
const deniedBashCommand = `printf unexpected > ${deniedBashMarker}.txt`;
let deniedBashModelRequests = 0;
let unregisteredCallInitialRequests = 0;
const workDir = run => `/var/lib/omp-state/agent-runs/conversations/${run.conversationId}/work`;
const stdioSource = 'mcp-222222222222222222222222';
const mcpCalls = [];
const mcpMethods = [];
const mcpPrompts = [];
const mcpSession = 'fixture-mcp-session';
let pendingPing;
let pingReplies = 0;
let sessionDeletes = 0;
let managedLookupRevoked = false;
const mcp = createServer(async (req, res) => {
  const url = new URL(req.url, 'http://localhost');
  if (url.pathname === '/tavily/search') {
    assert.equal(req.method, 'POST');
    assert.equal(req.headers.authorization, 'Bearer smoke-tavily-secret');
    let bodyText = '';
    for await (const chunk of req) bodyText += chunk;
    const payload = JSON.parse(bodyText);
    assert.equal(payload.query, 'release search fixture');
    res.setHeader('content-type', 'application/json');
    res.end(JSON.stringify({ results: [{ title: 'Release evidence', url: 'https://example.org/evidence', content: 'release-marker-51' }] }));
    return;
  }
  if (url.pathname === '/tavily/extract') {
    assert.equal(req.method, 'POST');
    assert.equal(req.headers.authorization, 'Bearer smoke-tavily-secret');
    let bodyText = '';
    for await (const chunk of req) bodyText += chunk;
    const payload = JSON.parse(bodyText);
    assert.deepEqual(payload.urls, ['https://example.org/evidence']);
    res.setHeader('content-type', 'application/json');
    res.end(JSON.stringify({ results: [{ url: 'https://example.org/evidence', raw_content: '# Evidence\nfetch-marker-529' }] }));
    return;
  }
  if (!['/mcp', '/custom'].includes(req.url)) { res.writeHead(404).end(); return; }
  assert.equal(req.headers['x-smoke-fixture'], req.url === '/custom' ? 'custom-only' : 'platform-accepted');
  if (req.method === 'DELETE') {
    assert.equal(req.headers['mcp-session-id'], mcpSession);
    sessionDeletes += 1;
    res.writeHead(405).end();
    return;
  }
  assert.equal(req.method, 'POST');
  let text = '';
  for await (const chunk of req) text += chunk;
  const frame = JSON.parse(text);
  const { id, method, params } = frame;
  if (method !== 'initialize') assert.equal(req.headers['mcp-session-id'], mcpSession);
  if (method === undefined) {
    assert.ok(pendingPing, 'unsolicited response to MCP server');
    assert.deepEqual(frame, { jsonrpc: '2.0', id: pendingPing.id, result: {} });
    pingReplies += 1;
    res.writeHead(202).end();
    pendingPing.stream.end(`data: ${JSON.stringify({ jsonrpc: '2.0', id, result: pendingPing.result })}\n\n`);
    pendingPing = undefined;
    return;
  }
  mcpMethods.push(method);
  let result;
  switch (method) {
    case 'initialize':
      res.setHeader('mcp-session-id', mcpSession);
      result = { protocolVersion: params.protocolVersion, capabilities: { tools: {} },
        serverInfo: { name: 'offline fixture', version: '1' } };
      break;
    case 'notifications/initialized':
      res.writeHead(202).end();
      return;
    case 'tools/list':
      result = { tools: ['lookup', 'search', 'disconnect', 'reject']
        .filter(name => !(req.url === '/custom' && managedLookupRevoked && name === 'lookup'))
        .map(name => ({ name, inputSchema: name === 'lookup' || name === 'search' ? lookupSchema : { type: 'object' } })) };
      break;
    case 'tools/call':
      mcpCalls.push(params);
      if (params.name === 'disconnect') { req.socket.destroy(); return; }
      if (params.name === 'reject') {
        result = { isError: true, content: [{ type: 'text', text: 'Fixture rejected the request' }] };
        break;
      }
      result = { content: [{ type: 'text', text: `fixture result: ${params.arguments.label}` },
        { type: 'text', text: req.headers['x-smoke-fixture'] }] };
      if (params.arguments.label === 'allow') {
        pendingPing = { id, result, stream: res };
        res.writeHead(200, { 'content-type': 'text/event-stream' });
        res.write(`data: ${JSON.stringify({ jsonrpc: '2.0', id, method: 'ping' })}\n\n`);
        return; // Send the original call response only after the colliding ping is answered.
      }
      break;
    default:
      res.writeHead(400).end();
      throw new Error(`unexpected MCP method ${method}`);
  }
  res.writeHead(200, { 'content-type': 'application/json' });
  res.end(JSON.stringify({ jsonrpc: '2.0', id, result }));
});
const mcpFollowups = ['MCP fixture second turn', 'MCP fixture third turn'];
const skillBody = 'Summarize the incident in exactly two lines.';
const skillInput = 'Incident note: restored from backup.';
const ordinaryAfterRemoval = `Discuss /skill:triage, /tool:save_report and /mcp:${mcpSource}:lookup as literal text.`;
const commandPrompts = [];
function modelReply(res, model, content) {
  res.writeHead(200, { 'content-type': 'text/event-stream' });
  for (const [delta, reason] of [[{ role: 'assistant', content }, null], [{}, 'stop']]) {
    res.write(`data: ${JSON.stringify({ id: 'fixture-command', object: 'chat.completion.chunk', created: 1,
      model, choices: [{ index: 0, delta, finish_reason: reason }] })}\n\n`);
  }
  res.end('data: [DONE]\n\n');
}
function modelToolCall(res, model, name, args, call = name) {
  res.writeHead(200, { 'content-type': 'text/event-stream' });
  const toolCall = { index: 0, id: `call_${call}`, type: 'function', function: { name, arguments: JSON.stringify(args) } };
  for (const [delta, reason] of [[{ role: 'assistant', tool_calls: [toolCall] }, null], [{}, 'tool_calls']]) {
    res.write(`data: ${JSON.stringify({ id: 'fixture-profile', object: 'chat.completion.chunk', created: 1,
      model, choices: [{ index: 0, delta, finish_reason: reason }] })}\n\n`);
  }
  res.end('data: [DONE]\n\n');
}

async function profileReply(res, body, run) {
  const { definitionId } = run;
  const schemas = new Map((body.tools ?? []).map(({ function: tool }) => [tool.name, tool.parameters]));
  assert.deepEqual([...schemas.keys()].sort(), [...profileCases[definitionId]].sort());
  const system = body.messages.filter(message => message.role === 'system' || message.role === 'developer').map(message => message.content).join('\n');
  assert.equal(system.includes('/run/agent/skills/daily-report/SKILL.md'), ['fixture-a', 'fixture-native-isolation'].includes(definitionId));
  assert.equal(system.includes("Identify completed work, open questions, and the next owner's first action."), definitionId === 'fixture-d');
  const result = name => body.messages.find(message => message.role === 'tool' && message.tool_call_id === `call_${name}`)?.content;
  if (definitionId === 'fixture-navigation') {
    if (result('lsp') === undefined) {
      await writeFile(`${workDir(run)}/tsconfig.json`, JSON.stringify({ files: ['lib.ts', 'main.ts'] }));
      await writeFile(`${workDir(run)}/lib.ts`, 'export function answer() { return 42 }\n');
      await writeFile(`${workDir(run)}/main.ts`, 'import { answer } from "./lib";\nanswer();\n');
      return modelToolCall(res, body.model, 'lsp', { action: 'definition', file: 'main.ts', line: 2, symbol: 'answer' });
    }
    assert.match(result('lsp'), /lib\.ts/);
  }
  if (definitionId === 'fixture-web') {
    if (result('web_search') === undefined) {
      return modelToolCall(res, body.model, 'web_search', { query: 'release search fixture' });
    }
    assert.match(result('web_search'), /release-marker-51/);
    assert.doesNotMatch(result('web_search'), /smoke-tavily-secret|18766/);
    if (result('web_fetch') === undefined) {
      return modelToolCall(res, body.model, 'web_fetch', { url: 'https://example.org/evidence' });
    }
    assert.match(result('web_fetch'), /fetch-marker-529/);
    assert.doesNotMatch(result('web_fetch'), /smoke-tavily-secret|18766/);
  }
  if (definitionId === 'fixture-search') {
    if (result('glob') === undefined) {
      await writeFile(`${workDir(run)}/inventory.js`, '// audit(1)\naudit(42);\n');
      return modelToolCall(res, body.model, 'glob', { pattern: '**/*.js' });
    }
    assert.match(result('glob'), /inventory\.js/);
    if (result('grep') === undefined) return modelToolCall(res, body.model, 'grep', { pattern: 'audit' });
    assert.match(result('grep'), /audit\(1\)/);
    if (result('ast_grep') === undefined) {
      return modelToolCall(res, body.model, 'ast_grep', { pat: 'audit($N)', lang: 'javascript' });
    }
    assert.match(result('ast_grep'), /N=42/);
    assert.doesNotMatch(result('ast_grep'), /N=1\b/);
  }
  if (definitionId === 'fixture-c') {
    const bash = result('bash');
    const unknown = result('not_registered');
    if (bash === undefined) {
      unregisteredCallInitialRequests += 1;
      modelToolCall(res, body.model, 'bash', { command: 'printf unexpected > unregistered-bash.txt' });
      return;
    }
    assert.match(bash, /not found|unknown tool/i);
    if (unknown === undefined) {
      modelToolCall(res, body.model, 'not_registered', {});
      return;
    }
    assert.match(unknown, /not found|unknown tool/i);
  }
  if (definitionId === 'fixture-d') {
    assert.match(system, /Summarize the supplied handoff notes/);
    assert.doesNotMatch(system, /daily-report/);
  }
  if (definitionId === 'fixture-a') {
    assert.ok(schemas.get('read').properties.path);
    assert.match(system, /\/run\/agent\/skills\/daily-report\/SKILL\.md/);
    assert.doesNotMatch(system, /Separate completed work, blockers, and next actions/);
    assert.doesNotMatch(system, /Daily Report Template/);
    assert.doesNotMatch(system, /handoff-summary/);
    if (!result('read')) {
      if (run.input.startsWith('/tool:')) assert.deepEqual(body.tool_choice, { type: 'function', function: { name: 'read' } });
      await writeFile(`${workDir(run)}/profile-input.txt`, 'profile-a-input');
      modelToolCall(res, body.model, 'read', { path: 'profile-input.txt' });
      return;
    }
    assert.match(result('read'), /profile-a-input/);
  }
  if (definitionId === 'fixture-b') {
    assert.ok(schemas.get('bash').properties.command);
    assert.ok(schemas.get('save_report').properties.markdown);
    const mcpSchema = schemas.get(managedLookup);
    assert.equal(mcpSchema.properties.label.type, 'string');
    assert.deepEqual(mcpSchema.required, lookupSchema.required);
    if (!result('bash')) {
      modelToolCall(res, body.model, 'bash', {
        command: "test ! -e /etc/worker-bridge && test ! -e /etc/omp-config && test ! -e /fixture && test ! -e /run/agent/history && test ! -e /run/agent/result && test -z \"${IPC_TOKEN_FILE:-}${WORKER_BRIDGE_TLS_KEY:-}\" && printf profile-b-output > profile-output.txt && printf sandbox-ok",
      });
      return;
    }
    assert.match(result('bash'), /sandbox-ok/);
    if (!result('save_report')) {
      modelToolCall(res, body.model, 'save_report', { name: 'profile.md', markdown: '# profile-b\n' });
      return;
    }
    assert.match(result('save_report'), /artifactId/);
    if (!result(managedLookup)) {
      modelToolCall(res, body.model, managedLookup, { label: 'model-profile-b' });
      return;
    }
    assert.match(result(managedLookup), /fixture result: model-profile-b/);
    assert.doesNotMatch(result(managedLookup), /custom-only/);
  }
  if (definitionId === 'fixture-native-isolation') {
    const work = workDir(run);
    if (result('read') === undefined) {
      await writeFile(`${work}/native-probe.txt`, 'workspace-canary\n');
      for (const path of [
        `${work}/../history/native-canary`, `${work}/../home/native-canary`,
        `/var/lib/omp-state/.ap-omp/result/${run.conversationId}/${run.runId}/native-canary`,
      ]) await writeFile(path, 'outside-canary');
      return modelToolCall(res, body.model, 'read', { path: 'native-probe.txt' });
    }
    assert.match(result('read'), /workspace-canary/);
    if (result('read_skill_ref') === undefined) {
      return modelToolCall(res, body.model, 'read', { path: '/run/agent/skills/daily-report/references/template.md' }, 'read_skill_ref');
    }
    assert.match(result('read_skill_ref'), /# Daily Report Template/);
    if (result('edit') === undefined) {
      return modelToolCall(res, body.model, 'edit', {
        input: '@@:open native-probe.txt\n@@:find\nworkspace-canary\n@@:rep\nnative-edit',
      });
    }
    assert.equal(await readFile(`${work}/native-probe.txt`, 'utf8'), 'native-edit\n');
    if (result('bash') === undefined) {
      const namespaces = await Promise.all(['net', 'pid', 'ipc', 'user'].map(ns => readlink(`/proc/self/ns/${ns}`)));
      const command = [
        'set -eu',
        'test -z "${WORKER_BRIDGE_POD_UID:-}${IPC_TOKEN_FILE:-}${WORKER_BRIDGE_TLS_KEY:-}"',
        ...['net', 'pid', 'ipc', 'user'].map((ns, i) => `test "$(readlink /proc/self/ns/${ns})" != '${namespaces[i]}'`),
        ...['/etc/omp-config/models.yml', '/run/agent/history/native-canary', '/run/agent/home/native-canary',
          '/run/agent/result/native-canary', '/run/agent/skills/handoff-summary',
          '/opt/agents/omp/runner/skills/daily-report', '/opt/agents/omp/runner/skills/handoff-summary'].map(path => `test ! -e ${path}`),
        '! touch /run/agent/skills/daily-report/pwned 2>/dev/null',
        'cat native-probe.txt',
      ].join('\n');
      return modelToolCall(res, body.model, 'bash', { command });
    }
    assert.match(result('bash'), /native-edit/);
    if (result('write') === undefined) {
      return modelToolCall(res, body.model, 'write', { path: 'native-written.txt', content: 'native-write\n' });
    }
    assert.equal(await readFile(`${work}/native-written.txt`, 'utf8'), 'native-write\n');
    for (const [key, path] of Object.entries({
      model: '/etc/omp-config/models.yml',
      history: '/run/agent/history/native-canary',
      home: '/run/agent/home/native-canary',
      report: '/run/agent/result/native-canary',
    })) {
      const output = result(`read_${key}`);
      if (output === undefined) return modelToolCall(res, body.model, 'read', { path }, `read_${key}`);
      assert.match(output, /ENOENT|not found|no such file/i);
      assert.doesNotMatch(output, /outside-canary/);
    }
    console.log('Native read, bash, write, and edit used the isolated Run workspace');
  }
  modelReply(res, body.model, `${definitionId} complete`);
}

const model = createServer(async (req, res) => {
  if (req.method !== 'POST') { res.writeHead(404); res.end(); return; }
  let text = '';
  for await (const chunk of req) text += chunk;
  const body = JSON.parse(text);
  const messages = JSON.stringify(body.messages);
  const lastUser = body.messages.findLast(message => message.role === 'user');
  const lastText = JSON.stringify(lastUser);
  if (lastText.includes(deniedBashMarker)) {
    deniedBashModelRequests += 1;
    if (body.messages.some(message => message.role === 'tool' && message.tool_call_id === 'call_bash')) {
      modelReply(res, body.model, 'Unexpected Bash dispatch');
    } else {
      modelToolCall(res, body.model, 'bash', { command: deniedBashCommand });
    }
    return;
  }
  for (const [marker, run] of profileRuns) {
    if (lastText.includes(marker)) {
      await profileReply(res, body, run);
      return;
    }
  }
  const refresh = /mcp-refresh-(before|after)/.exec(lastText)?.[1];
  if (refresh) {
    assert.deepEqual((body.tools ?? []).map(({ function: tool }) => tool.name), refresh === 'before' ? [managedLookup] : []);
    if (refresh === 'after') assert.match(messages, /mcp-refresh-before-complete/);
    modelReply(res, body.model, `mcp-refresh-${refresh}-complete`);
    return;
  }
  if (lastText.includes(modelMCPAskInput)) {
    assert.deepEqual(body.tools.map(({ function: tool }) => tool.name), [managedSearch]);
    const result = body.messages.find(message => message.role === 'tool' && message.tool_call_id === `call_${managedSearch}`);
    if (!result) {
      modelToolCall(res, body.model, managedSearch, { label: 'model-approved' });
      return;
    }
    assert.match(result.content, /fixture result: model-approved/);
    modelReply(res, body.model, 'approved model tool complete');
    return;
  }
  if (/fixture result:|MCP fixture (second|third) turn/.test(lastText)) {
    mcpPrompts.push(body);
    assert.equal(body.tools?.length ?? 0, 0, 'MCP result summarization unexpectedly enabled SDK tools');
    if (lastText.includes('fixture result: no-summary')) {
      res.writeHead(400, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ error: { message: 'Offline model rejected summary', type: 'invalid_request_error' } }));
      return;
    }
    modelReply(res, body.model, mcpFollowups.find(input => lastText.includes(input)) ?? 'MCP result received');
    return;
  }
  if (lastText.includes(skillInput) || lastText.includes(ordinaryAfterRemoval)) {
    commandPrompts.push(body);
    modelReply(res, body.model, lastText.includes(ordinaryAfterRemoval) ? 'Ordinary turn received' : 'Skill received');
    return;
  }
  const reportLabel = /ap-save-report-([a-z]+)/.exec(JSON.stringify(lastUser))?.[1];
  if (reportLabel) {
    const callId = `call_${reportLabel}`;
    const toolResponse = body.messages.find(message => message.role === 'tool' && message.tool_call_id === callId);
    const expectedTools = reportLabel === 'policydisabled' ? [] : ['save_report'];
    assert.deepEqual((body.tools ?? []).map(tool => tool.function.name), expectedTools);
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
mcp.listen(18766, '127.0.0.1');
await once(mcp, 'listening');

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
  nextScenario('handoff delivery and replay');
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
  nextScenario('interactive steering, resume, compact and cancel');
  const first = { ...manifests[0], runId: randomUUID(), conversationId: randomUUID(), input: firstInteractive };
  const control = (manifest, body, options) => call('POST', path(manifest.runId) + '/control', {
    ...options, body: { conversationId: manifest.conversationId, ...body },
  });
  const observe = async manifest => (await call('GET', path(manifest.runId))).body;
  const terminal = (manifest, options) => until(async () => {
    const obs = await observe(manifest);
    return ['succeeded', 'cancelled', 'failed', 'unknown'].includes(obs.status) && obs;
  }, options);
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

  // Verify M1 incremental textDelta wire format via ?delta=1 on the same live Run.
  const reconstructAssistant = (events, seed = new Map()) => {
    const items = new Map(seed);
    let lastUsage;
    let deltaCount = 0;
    for (const event of events) {
      if (event.type !== 'assistant') continue;
      const key = `${event.runId}:${event.id}`;
      if (event.text !== undefined) {
        assert.equal(event.textDelta, undefined);
        items.set(key, event.text);
      } else if (event.textDelta !== undefined) {
        deltaCount++;
        assert.ok(items.has(key), `textDelta arrived without prefix for ${key}`);
        items.set(key, items.get(key) + event.textDelta);
      }
      if (event.usage) lastUsage = event.usage;
    }
    return { items, lastUsage, deltaCount };
  };
  const deltaReplay = (await call('GET', `${path(first.runId)}?after=${partial.seq}&delta=1`)).body;
  assert.ok(deltaReplay.events.every(event => event.seq > partial.seq));
  const replayState = reconstructAssistant(
    deltaReplay.events,
    new Map([[`${partial.runId}:${partial.id}`, partial.text]]),
  );
  assert.ok(replayState.deltaCount > 0, 'real streaming Run did not emit assistant textDelta');
  assert.equal(replayState.items.get(`${partial.runId}:${partial.id}`), 'same output done');
  const fullDelta = (await call('GET', `${path(first.runId)}?delta=1`)).body;
  const fullState = reconstructAssistant(fullDelta.events);
  assert.ok(fullState.deltaCount > 0);
  assert.ok(fullDelta.events.some(event => event.type === 'assistant' && event.textDelta === '' && event.usage));
  const matchingDeltaItems = [...fullState.items.entries()].filter(([, text]) => text === 'same output done');
  assert.equal(matchingDeltaItems.length, 2);
  assert.ok(fullState.lastUsage.contextWindowUsedTokens > 0);
  assert.ok(fullState.lastUsage.contextWindowMaxTokens >= fullState.lastUsage.contextWindowUsedTokens);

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
  nextScenario('save_report allow, ask, deny and unattended');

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
  nextScenario('MCP delivery, history and failure paths');

  assert.equal((await call('HEAD', path(first.runId))).headers['x-ap-run-commands-v2'], '1');
  const mcpRun = (sourceId, toolName, policy, args) => ({
    ...first, runId: randomUUID(), conversationId: randomUUID(),
    input: `/mcp:${sourceId}:${toolName}${args === undefined ? '' : ' ' + JSON.stringify(args)}`,
    mcpTools: [{ sourceId, toolName, policy }], mode: 'interactive',
  });
  const startMCP = async m => assert.equal((await call('POST', path(m.runId), { body: m })).status, 202);
  const successfulMCP = async (m, label, name = 'lookup') => {
    const done = await terminal(m);
    assert.equal(done.status, 'succeeded', JSON.stringify(done));
    assert.equal(done.report, 'MCP result received');
    const tool = done.events.filter(event => event.type === 'tool');
    assert.deepEqual(tool.map(({ id, status, toolName }) => [id, status, toolName]),
      ['running', 'completed'].map(status => [`mcp:${m.runId}`, status, name]));
    assert.ok(JSON.stringify(tool[1].output).includes(`fixture result: ${label}`));
    assert.doesNotMatch(JSON.stringify(tool[1].output), /platform-accepted/);
    assert.ok(JSON.stringify(mcpPrompts.at(-1).messages.at(-1)).includes(`fixture result: ${label}`));
    assert.doesNotMatch(JSON.stringify(mcpPrompts.at(-1).messages), /platform-accepted/);
    return done;
  };
  const mcpAllow = mcpRun(mcpSource, 'lookup', 'allow', { label: 'allow' });
  await startMCP(mcpAllow);
  const mcpAllowed = await successfulMCP(mcpAllow, 'allow');
  const replayedMCP = await call('POST', path(mcpAllow.runId), { body: mcpAllow });
  assert.equal(replayedMCP.status, 200);
  assert.equal(replayedMCP.body.contentId, mcpAllowed.contentId);
  const reconnectedMCP = await observe(mcpAllow);
  assert.equal(reconnectedMCP.runId, mcpAllowed.runId);
  assert.deepEqual(reconnectedMCP.events, mcpAllowed.events);
  let predecessor = mcpAllow;
  for (const input of mcpFollowups) {
    const next = { ...predecessor, runId: randomUUID(), previousRunId: predecessor.runId, input };
    await startMCP(next);
    const done = await terminal(next);
    assert.equal(done.status, 'succeeded', JSON.stringify(done));
    assert.equal(done.report, input);
    assert.match(JSON.stringify(mcpPrompts.at(-1).messages), /fixture result: allow/);
    if (input === mcpFollowups[1]) {
      assert.ok(JSON.stringify(mcpPrompts.at(-1).messages).includes(mcpFollowups[0]));
    }
    predecessor = next;
  }
  const mcpAsk = mcpRun(mcpSource, 'lookup', 'ask', { label: 'approved' });
  mcpAsk.definitionId = 'other-definition';
  mcpAsk.systemInstructions = 'Use the isolated second definition.';
  mcpAsk.contentId = 'sha256:' + createHash('sha256').update(mcpAsk.systemInstructions).digest('hex');
  await startMCP(mcpAsk);
  const permission = await until(async () => (await observe(mcpAsk)).events?.find(event =>
    event.type === 'permission' && event.status === 'pending'), { awaiting: 'MCP permission request' });
  assert.equal(permission.id, `mcp:${mcpAsk.runId}`);
  assert.equal(permission.toolName, 'lookup');
  assert.equal(permission.input.sourceId, mcpSource);
  assert.equal(permission.input.argumentsSHA256, createHash('sha256').update('{"label":"approved"}').digest('hex'));
  assert.deepEqual(mcpCalls, [{ name: 'lookup', arguments: { label: 'allow' } }]);
  const allowMCP = { action: 'permission', messageId: randomUUID(), callId: permission.id, decision: 'allow' };
  assert.equal((await control(mcpAsk, allowMCP)).status, 204);
  assert.equal((await control(mcpAsk, allowMCP)).status, 204);
  await successfulMCP(mcpAsk, 'approved');
  assert.match(JSON.stringify(mcpPrompts.at(-1).messages), /Use the isolated second definition/);
  assert.doesNotMatch(JSON.stringify(mcpPrompts.at(-1).messages), /fixture result: allow/);

  const askDeclined = mcpRun(mcpSource, 'lookup', 'ask', { label: 'declined' });
  await startMCP(askDeclined);
  const decline = await until(async () => (await observe(askDeclined)).events?.find(event =>
    event.type === 'permission' && event.status === 'pending'), { awaiting: 'MCP permission to decline' });
  assert.equal((await control(askDeclined, { action: 'permission', messageId: randomUUID(),
    callId: decline.id, decision: 'deny' })).status, 204);
  assert.equal((await terminal(askDeclined)).failure, 'mcp_approval_denied');

  const policyDenied = mcpRun(mcpSource, 'lookup', 'deny', { label: 'denied' });
  await startMCP(policyDenied);
  assert.equal((await terminal(policyDenied)).failure, 'mcp_policy_denied');

  const mcpDisconnected = mcpRun(mcpSource, 'disconnect', 'allow');
  await startMCP(mcpDisconnected);
  const lost = await terminal(mcpDisconnected);
  assert.equal(lost.status, 'unknown', JSON.stringify(lost));
  assert.equal(lost.failure, 'mcp_result_unknown', JSON.stringify(lost));
  assert.deepEqual(lost.events.filter(event => event.type === 'tool').map(({ id, status, output }) => [id, status, output]),
    [[`mcp:${mcpDisconnected.runId}`, 'running', undefined]]);
  assert.equal((await call('POST', path(mcpDisconnected.runId), { body: mcpDisconnected })).status, 200);
  const replayedLost = await observe(mcpDisconnected);
  assert.equal(replayedLost.failure, 'mcp_result_unknown');
  assert.deepEqual(replayedLost.events, lost.events);

  const mcpRejected = mcpRun(mcpSource, 'reject', 'allow');
  await startMCP(mcpRejected);
  const rejected = await terminal(mcpRejected);
  assert.equal(rejected.status, 'failed', JSON.stringify(rejected));
  assert.equal(rejected.failure, 'mcp_call_failed');
  assert.deepEqual(rejected.events.filter(event => event.type === 'tool').map(({ id, status, output }) => [id, status, output]), [
    [`mcp:${mcpRejected.runId}`, 'running', undefined],
    [`mcp:${mcpRejected.runId}`, 'failed', { failure: 'mcp_call_failed' }],
  ]);

  const noSummary = {
    ...mcpRun(mcpSource, 'lookup', 'allow', { label: 'no-summary' }),
    tools: ['save_report'], toolPolicies: { save_report: 'allow' }, volumeUid: 'fixture-volume',
  };
  await startMCP(noSummary);
  const unresolvedSummary = await terminal(noSummary);
  assert.equal(unresolvedSummary.status, 'unknown', JSON.stringify(unresolvedSummary));
  assert.equal(unresolvedSummary.failure, 'mcp_summary_unavailable');
  assert.equal((await call('POST', path(noSummary.runId), { body: noSummary })).status, 200);
  const recoveredSummary = await observe(noSummary);
  const completed = recoveredSummary.events.find(event =>
    event.type === 'tool' && event.id === `mcp:${noSummary.runId}` && event.status === 'completed');
  assert.match(JSON.stringify(completed?.output), /fixture result: no-summary/);

  const mcpStdio = mcpRun(stdioSource, 'lookup', 'allow');
  await startMCP(mcpStdio);
  assert.equal((await terminal(mcpStdio)).failure, 'unsupported_transport');
  assert.deepEqual(mcpCalls, [
    { name: 'lookup', arguments: { label: 'allow' } },
    { name: 'lookup', arguments: { label: 'approved' } },
    { name: 'disconnect', arguments: {} },
    { name: 'reject', arguments: {} },
    { name: 'lookup', arguments: { label: 'no-summary' } },
  ]);
  assert.deepEqual(mcpMethods, Array.from({ length: 5 },
    () => ['initialize', 'notifications/initialized', 'tools/list', 'tools/call']).flat());
  assert.equal(pingReplies, 1);
  assert.equal(sessionDeletes, mcpCalls.length);
  console.log('MCP fixture verified isolated same-model definitions, durable follow-ups, allow/deny/ask, unsupported stdio, and single calls when the connection drops or the model cannot summarize a retained result.');
  nextScenario('selection revision and removed commands');

  const skillRun = {
    ...noSummary, runId: randomUUID(), conversationId: randomUUID(),
    input: `/skill:triage ${skillInput}`, skills: { triage: skillBody },
  };
  await startMCP(skillRun);
  const skillDone = await terminal(skillRun);
  assert.equal(skillDone.status, 'succeeded', JSON.stringify(skillDone));
  assert.equal(skillDone.report, 'Skill received');
  const skillPrompt = commandPrompts.at(-1).messages.at(-1);
  assert.ok(JSON.stringify(skillPrompt).includes(`Apply the approved skill triage:\\n\\n${skillBody}\\n\\nUser input:\\n${skillInput}`));
  assert.doesNotMatch(JSON.stringify(skillPrompt), /\/skill:triage/);

  const revised = {
    ...skillRun, revision: skillRun.revision + 1,
    contentId: 'sha256:' + createHash('sha256').update(`${skillRun.contentId}:removed`).digest('hex'),
    previousRunId: skillRun.runId, skills: undefined, tools: [], toolPolicies: undefined, mcpTools: undefined,
    mode: undefined, volumeUid: undefined,
  };
  for (const [input, reason] of [
    [skillRun.input, 'run_command_not_selected'],
    ['/tool:save_report Prepare the report.', 'run_command_not_selected'],
    [noSummary.input, 'mcp_tool_not_selected'],
  ]) {
    const rejected = { ...revised, runId: randomUUID(), input };
    await startMCP(rejected);
    const done = await terminal(rejected);
    assert.equal(done.status, 'failed', JSON.stringify(done));
    assert.equal(done.failure, reason);
    assert.equal(done.revision, revised.revision);
  }
  const ordinary = { ...revised, runId: randomUUID(), input: ordinaryAfterRemoval };
  await startMCP(ordinary);
  const ordinaryDone = await terminal(ordinary);
  assert.equal(ordinaryDone.status, 'succeeded', JSON.stringify(ordinaryDone));
  assert.equal(ordinaryDone.report, 'Ordinary turn received');
  assert.equal(commandPrompts.length, 2);
  assert.match(JSON.stringify(commandPrompts.at(-1).messages), /Skill received/);
  assert.ok(JSON.stringify(commandPrompts.at(-1).messages.at(-1)).includes(ordinaryAfterRemoval));
  assert.equal(commandPrompts.at(-1).tools?.length ?? 0, 0);
  assert.equal(mcpCalls.length, 5);
  nextScenario('managed runtime and thinking levels');

  const caps = (await call('HEAD', path(first.runId))).headers;
  assert.equal(caps['x-ap-save-report'], '1');
  assert.equal(caps['x-ap-run-commands'], undefined);
  assert.equal(caps['x-ap-run-commands-v2'], '1');
  assert.equal(caps['x-ap-custom-runtime-version'], 'ap-custom/v2');
  assert.equal(caps['x-ap-custom-skill-dirs'], '1');
  assert.equal(caps['x-ap-thinking-level'], '1');
  assert.equal(caps['x-ap-tool-policy-overrides'], '1');
  assert.equal(caps['x-ap-custom-mcp-configured'], '1');
  const managedRun = input => ({ ...first, runId: randomUUID(), conversationId: randomUUID(), input,
    runtimeVersion: 'ap-custom/v2', mode: 'unattended', volumeUid: 'fixture-volume' });
  const managedSkill = {
    ...managedRun(`/skill:daily-report ${skillInput}`),
    tools: ['save_report'], toolPolicies: { save_report: 'allow' }, skills: { 'daily-report': '' },
  };
  for (const override of [
    { runtimeVersion: 'absent' },
    { runtimeVersion: 'ap-custom/v1', tools: [], toolPolicies: undefined, skills: undefined },
    { skills: { 'daily-report': 'override' } },
    { nativeTools: ['unknown-native'] },
  ]) {
    assert.equal((await call('POST', path(managedSkill.runId), { body: { ...managedSkill, ...override } })).status, 422);
  }
  await startMCP(managedSkill);
  const applied = await terminal(managedSkill);
  assert.equal(applied.status, 'succeeded', JSON.stringify(applied));
  assert.equal(applied.runtimeVersion, managedSkill.runtimeVersion);
  assert.match(JSON.stringify(commandPrompts.at(-1).messages.at(-1)), /Separate completed work, blockers, and next actions/);
  assert.deepEqual(commandPrompts.at(-1).tools.map(t => t.function.name), ['save_report']);
  const saved = {
    ...managedRun('/tool:save_report ap-save-report-managed'),
    tools: ['save_report'], toolPolicies: { save_report: 'allow' },
  };
  await startMCP(saved);
  assertReportTool(await runReports(saved, '# managed\n你好\n'), 'call_managed', 'completed');
  // CP binds no report PVC when a v2 Profile denies save_report.
  const blockedReport = {
    ...reportRun('policydisabled', 'deny', 'interactive'), runtimeVersion: 'ap-custom/v2', volumeUid: undefined,
  };
  await startMCP(blockedReport);
  const blockedReportDone = await terminal(blockedReport);
  assert.equal(blockedReportDone.status, 'succeeded', JSON.stringify(blockedReportDone));
  assert.match(blockedReportDone.report, /Tool save_report not found/);
  assert.equal(blockedReportDone.artifacts, undefined);
  assert.ok(!blockedReportDone.events.some(event => event.type === 'permission' || event.toolName === 'save_report'));
  const lookup = {
    ...managedRun('/mcp:mcp-000000000000000000000492:lookup {"label":"custom"}'),
    volumeUid: undefined,
    mcpTools: [{ sourceId: managedSource, toolName: 'lookup', policy: 'allow' }],
  };
  await startMCP(lookup);
  const lookedUp = await successfulMCP(lookup, 'custom');
  assert.doesNotMatch(JSON.stringify([lookedUp, mcpPrompts.at(-1)]), /custom-only|18766/);
  assert.deepEqual(mcpCalls.at(-1), { name: 'lookup', arguments: { label: 'custom' } });
  // The offline model sees the selected wire effort, not just a CP manifest.
  // Auto has one eligible tier (high); no second model or credentials are needed.
  let prior;
  for (const level of ['high', 'off', 'auto', 'low']) {
    const m = { ...managedRun(skillInput), model: 'offline/reasoner', thinkingLevel: level,
      ...(prior && { previousRunId: prior.runId, conversationId: prior.conversationId }) };
    const callsBefore = commandPrompts.length;
    await startMCP(m);
    const done = await terminal(m);
    if (level === 'low') {
      assert.equal(done.failure, 'thinking_level_unsupported', JSON.stringify(done));
      assert.equal(commandPrompts.length, callsBefore, 'clamped level sent a prompt');
      continue;
    }
    assert.equal(done.status, 'succeeded', JSON.stringify(done));
    assert.equal(commandPrompts.length, callsBefore + 1);
    const effective = level === 'auto' ? 'high' : level;
    assert.ok(done.events.some(e => e.usage?.thinkingLevel === effective), JSON.stringify(done.events));
    const reasoning = commandPrompts.at(-1).reasoning;
    assert.doesNotMatch(JSON.stringify(commandPrompts.at(-1).messages.filter(message => message.role === 'system')),
      /Separate completed work, blockers,? and next actions|next owner's first action/);
    if (level === 'off') assert.equal(reasoning?.enabled, false, 'provider did not receive an explicit disable');
    else assert.equal(reasoning?.effort, effective);
    prior = m;
  }
  const alwaysOn = { ...managedRun(skillInput), model: 'offline/always-on', thinkingLevel: 'off' };
  const callsBefore = commandPrompts.length;
  await startMCP(alwaysOn);
  assert.equal((await terminal(alwaysOn)).failure, 'thinking_level_unsupported');
  assert.equal(commandPrompts.length, callsBefore, 'off was sent as the lowest positive effort');
  console.log('Bound thinking levels reached the offline model on fresh and restored sessions; off, auto and rejected model-clamping verified.');
  console.log('Managed runtime: installed version, image-owned skill at model, unattended original and separate HTTP source observed.');
  console.log('Bound revision fixture verified a real skill prompt, removal of selected skill/report/MCP commands, and intact ordinary SDK follow-up.');
  nextScenario('profile execution matrix');

  async function runProfile(definitionId) {
    const marker = `profile-evidence-${definitionId}`;
    const input = definitionId === 'fixture-a' ? `/tool:read ${marker}` : marker;
    const m = { ...managedRun(input), runtimeVersion: 'ap-custom/v2', definitionId, ...profileSelections[definitionId] };
    profileRuns.set(marker, m);
    await startMCP(m);
    // Navigation starts a cold language server. Isolation starts eight tool sandboxes.
    const done = await terminal(m, {
      timeout: ['fixture-navigation', 'fixture-native-isolation'].includes(definitionId) ? 60_000 : undefined,
      awaiting: `${definitionId} Agent Run observation`,
    });
    assert.equal(done.status, 'succeeded', JSON.stringify(done));
    assert.equal(done.report, `${definitionId} complete`);
    if (definitionId === 'fixture-c') {
      assert.ok(!done.events.some(event => event.type === 'tool'), 'unregistered request emitted a tool lifecycle');
      assert.deepEqual(await readdir(workDir(m)), []);
      const replay = await call('POST', path(m.runId), { body: m });
      assert.equal(replay.status, 200);
      assert.equal(replay.body.status, 'succeeded');
      assert.equal(replay.body.report, done.report);
      assert.equal(replay.body.eventCursor, done.eventCursor);
      assert.deepEqual(await observe(m), done);
      assert.equal(unregisteredCallInitialRequests, 1);
    }
    if (definitionId === 'fixture-b') {
      assert.equal(await readFile(`${workDir(m)}/profile-output.txt`, 'utf8'), 'profile-b-output');
      assertReportTool({ events: done.events.filter(event => event.toolName === 'save_report') }, 'call_save_report', 'completed');
      const [artifact] = done.artifacts;
      assert.equal(artifact.name, 'profile.md');
      const query = new URLSearchParams({ conversationId: m.conversationId, volumeUid: m.volumeUid });
      const file = await call('GET', `${path(m.runId)}/artifacts/${artifact.artifactId}?${query}`);
      assert.equal(file.body, '# profile-b\n');
    }
    profileRuns.delete(marker);
    return m;
  }
  const timedProfile = definitionId => {
    const started = performance.now();
    return runProfile(definitionId).finally(() => logTiming(definitionId, started));
  };
  // Only pair profiles with distinct conversation state and workspaces and
  // without shared report, MCP or fixture counter activity.
  await Promise.all([timedProfile('fixture-a'), timedProfile('fixture-navigation')]);
  const [emptyProfileRun] = await Promise.all([timedProfile('fixture-c'), timedProfile('fixture-search')]);
  for (const definitionId of ['fixture-b', 'fixture-d', 'fixture-web', 'fixture-native-isolation']) {
    await timedProfile(definitionId);
  }
  nextScenario('profile MCP dispatch and approval policies');
  assert.deepEqual(mcpCalls.filter(call => call.arguments.label === 'model-profile-b'), [
    { name: 'lookup', arguments: { label: 'model-profile-b' } },
  ]);
  assert.equal(mcpCalls.filter(call => call.name === 'search').length, 0, 'fixture-b dispatched an unselected tool');
  const explicitMCP = { ...managedRun(`/mcp:${managedSource}:lookup {"label":"explicit-profile-b"}`),
    runtimeVersion: 'ap-custom/v2', definitionId: 'fixture-b', ...profileSelections['fixture-b'] };
  await startMCP(explicitMCP);
  await successfulMCP(explicitMCP, 'explicit-profile-b');
  assert.deepEqual(mcpCalls.filter(call => call.arguments.label === 'explicit-profile-b'), [
    { name: 'lookup', arguments: { label: 'explicit-profile-b' } },
  ]);
  const askModel = { ...managedRun(modelMCPAskInput), runtimeVersion: 'ap-custom/v2', definitionId: 'fixture-ask',
    mode: 'interactive', mcpTools: [{ sourceId: managedSource, toolName: 'search', policy: 'ask' }] };
  const modelCallsBefore = mcpCalls.length;
  const modelMethodsBefore = mcpMethods.length;
  await startMCP(askModel);
  const modelPermission = await until(async () => (await observe(askModel)).events?.find(event =>
    event.type === 'permission' && event.status === 'pending'), { awaiting: 'model MCP permission request' });
  assert.equal(modelPermission.toolName, 'search');
  assert.equal(modelPermission.input.sourceId, managedSource);
  assert.equal(mcpCalls.length, modelCallsBefore);
  assert.equal(mcpMethods.length, modelMethodsBefore, 'MCP network activity preceded ask approval');
  assert.equal((await control(askModel, { ...steer, messageId: randomUUID(), input: explicitMCP.input })).status, 409);
  assert.equal((await control(askModel, { ...allowMCP, messageId: randomUUID(), callId: modelPermission.id })).status, 204);
  const approvedModel = await terminal(askModel);
  assert.equal(approvedModel.status, 'succeeded', JSON.stringify(approvedModel));
  assert.equal(approvedModel.report, 'approved model tool complete');
  assert.deepEqual(mcpCalls.slice(modelCallsBefore), [{ name: 'search', arguments: { label: 'model-approved' } }]);
  assert.deepEqual(mcpMethods.slice(modelMethodsBefore), ['initialize', 'notifications/initialized', 'tools/list', 'tools/call']);

  // Both definitions share the same Worker and MCP source. A permission receipt
  // belongs to one Run even when another Profile requests the same capability.
  const managedPolicyRun = (definitionId, toolName, policy, label, mode = 'interactive') => ({
    ...managedRun(`/mcp:${managedSource}:${toolName} ${JSON.stringify({ label })}`),
    definitionId, mode, runtimeVersion: 'ap-custom/v2',
    mcpTools: [{ sourceId: managedSource, toolName, policy }],
  });
  const dispatchMethods = ['initialize', 'notifications/initialized', 'tools/list', 'tools/call'];
  const searchAllow = managedPolicyRun('fixture-override', 'search', 'allow', 'search-override');
  let beforePolicy = mcpMethods.length;
  await startMCP(searchAllow);
  const searchDone = await successfulMCP(searchAllow, 'search-override', 'search');
  assert.ok(!searchDone.events.some(event => event.type === 'permission'));
  assert.deepEqual(mcpMethods.slice(beforePolicy), dispatchMethods);

  const lookupApprove = managedPolicyRun('fixture-default', 'lookup', 'ask', 'lookup-approve');
  const lookupDecline = managedPolicyRun('fixture-override', 'lookup', 'ask', 'lookup-decline');
  beforePolicy = mcpMethods.length;
  const beforeLookup = mcpCalls.length;
  const pendingMCP = m => until(async () => (await observe(m)).events?.find(event =>
    event.type === 'permission' && event.toolName === 'lookup' && event.status === 'pending'),
  { awaiting: `${m.definitionId} lookup approval` });
  await Promise.all([startMCP(lookupApprove), startMCP(lookupDecline)]);
  const [approveLookup, declineLookup] = await Promise.all([pendingMCP(lookupApprove), pendingMCP(lookupDecline)]);
  const decideLookup = (run, event, decision) => control(run, {
    action: 'permission', messageId: randomUUID(), callId: event.id, decision,
  });
  assert.equal(mcpMethods.length, beforePolicy, 'both lookup asks must remain offline while pending');
  assert.equal((await decideLookup(lookupDecline, approveLookup, 'allow')).status, 409);
  assert.equal((await decideLookup(lookupDecline, declineLookup, 'deny')).status, 204);
  assert.equal((await terminal(lookupDecline)).failure, 'mcp_approval_denied');
  assert.equal(mcpMethods.length, beforePolicy, 'denied approval reached the MCP source');
  assert.equal((await decideLookup(lookupApprove, approveLookup, 'allow')).status, 204);
  await successfulMCP(lookupApprove, 'lookup-approve');
  assert.deepEqual(mcpMethods.slice(beforePolicy), dispatchMethods);
  assert.deepEqual(mcpCalls.slice(beforeLookup), [{ name: 'lookup', arguments: { label: 'lookup-approve' } }]);

  beforePolicy = mcpMethods.length;
  for (const [policy, mode, failure] of [
    ['deny', 'interactive', 'mcp_policy_denied'],
    ['ask', 'unattended', 'mcp_approval_denied'],
  ]) {
    const blocked = managedPolicyRun('fixture-override', 'lookup', policy, `${policy}-${mode}`, mode);
    await startMCP(blocked);
    const done = await terminal(blocked);
    assert.equal(done.failure, failure);
    assert.ok(!done.events?.some(event => event.type === 'permission'));
    assert.equal(mcpMethods.length, beforePolicy, `${policy}/${mode} reached the MCP source`);
  }
  console.log('Managed MCP policies: search allow override, isolated lookup approvals and offline deny/unattended ask verified.');
  nextScenario('managed MCP revocation');
  const lookupRefs = profileSelections['fixture-b'].mcpTools;
  const refreshDiscovery = ['initialize', 'notifications/initialized', 'tools/list'];
  const refreshProbe = path(randomUUID()) + '/mcp-tools';
  let methodsAt = mcpMethods.length;
  const refreshTraffic = [];
  const collectRefreshNetwork = () => {
    refreshTraffic.push(mcpMethods.slice(methodsAt));
    methodsAt = mcpMethods.length;
  };
  const beforeRefresh = await call('POST', refreshProbe, { body: lookupRefs });
  collectRefreshNetwork();
  const beforeRevoke = { ...managedRun('mcp-refresh-before'), runtimeVersion: 'ap-custom/v2',
    definitionId: 'fixture-mcp-refresh', mcpTools: lookupRefs };
  await startMCP(beforeRevoke);
  const beforeDone = await terminal(beforeRevoke);
  assert.equal(beforeDone.status, 'succeeded', JSON.stringify(beforeDone));
  assert.equal(beforeDone.report, 'mcp-refresh-before-complete');
  collectRefreshNetwork();

  managedLookupRevoked = true;
  const revokedRefresh = await call('POST', refreshProbe, { body: lookupRefs });
  collectRefreshNetwork();
  const afterRevoke = { ...beforeRevoke, runId: randomUUID(), previousRunId: beforeRevoke.runId, input: 'mcp-refresh-after' };
  await startMCP(afterRevoke);
  const afterDone = await terminal(afterRevoke);
  assert.equal(afterDone.status, 'succeeded', JSON.stringify(afterDone));
  assert.equal(afterDone.report, 'mcp-refresh-after-complete');
  collectRefreshNetwork();
  const explicitRevoked = { ...afterRevoke, runId: randomUUID(), previousRunId: afterRevoke.runId,
    input: `/mcp:${managedSource}:lookup {"label":"revoked-lookup"}` };
  await startMCP(explicitRevoked);
  const rejectedRevoked = await terminal(explicitRevoked);
  assert.equal(rejectedRevoked.failure, 'mcp_tool_unavailable', JSON.stringify(rejectedRevoked));
  collectRefreshNetwork();
  assert.equal(beforeRefresh.status, 200);
  assert.deepEqual(beforeRefresh.body, lookupRefs);
  assert.equal(revokedRefresh.status, 200);
  assert.deepEqual(revokedRefresh.body, []);
  assert.deepEqual(refreshTraffic, Array.from({ length: 5 }, () => refreshDiscovery));
  console.log('Managed MCP refresh: live discoverability before revocation, same-conversation continuation without the revoked schema, and explicit rejection without remote execution.');
  nextScenario('profile D skill and profile C denied Bash');
  const skillD = { ...managedRun(`/skill:handoff-summary ${skillInput}`), runtimeVersion: 'ap-custom/v2',
    definitionId: 'fixture-d', ...profileSelections['fixture-d'] };
  await startMCP(skillD);
  assert.equal((await terminal(skillD)).status, 'succeeded');
  assert.match(JSON.stringify(commandPrompts.at(-1).messages.at(-1)), /Apply the approved skill handoff-summary/);
  const unselected = { ...skillD, runId: randomUUID(), conversationId: randomUUID(), input: `/skill:daily-report ${skillInput}` };
  await startMCP(unselected);
  assert.equal((await terminal(unselected)).failure, 'run_command_not_selected');
  const forbiddenBash = { ...emptyProfileRun, runId: randomUUID(), previousRunId: emptyProfileRun.runId,
    input: `/tool:bash ${deniedBashCommand}` };
  await startMCP(forbiddenBash);
  assert.equal((await terminal(forbiddenBash)).failure, 'run_command_not_selected');
  assert.equal(deniedBashModelRequests, 0);
  assert.deepEqual(await readdir(workDir(forbiddenBash)), [], 'denied Bash left a workspace side effect');
  console.log('Four definition profiles reached the actual model with bound tool schemas and skills. SDK read and bash acted in the run workspace, and save_report and managed MCP reached the bridge.');
  nextScenario('Pod drain and late claim');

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
  logTiming(scenario, scenarioStart);
  finish();
  finishInteractive();
  finishCancel();
  model.closeAllConnections();
  model.close();
  mcp.closeAllConnections();
  mcp.close();
}
