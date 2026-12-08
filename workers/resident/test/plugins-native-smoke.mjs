// Composed-worker smoke: native plugins and ap-omp through real RPC/Paseo, loopback model
// protocol fixture only. Run twice with the same role volumes, second --restore.
import assert from 'node:assert/strict';
import { EventEmitter, once } from 'node:events';
import { createHash, randomBytes } from 'node:crypto';
import { createServer } from 'node:http';
import { createServer as createHttpsServer } from 'node:https';
import { createConnection } from 'node:net';
import { createInterface } from 'node:readline';
import { spawn, execFileSync } from 'node:child_process';
import { readFile, writeFile, mkdir, realpath, rm } from 'node:fs/promises';
import { setTimeout as delay } from 'node:timers/promises';
import { connectLocalPaseo } from '/opt/agent-runtime/dist/paseo/client.js';
import { loadOrCreateDaemonKeyPair } from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js';

const restoring = process.argv.includes('--restore');
assert.match(execFileSync('codex', ['--version'], { encoding: 'utf8' }), /0\.169\.0/);
assert.equal(execFileSync('omp', ['--version'], { encoding: 'utf8' }).trim(), 'omp/19.1.1');
assert.equal(execFileSync('bun', ['--version'], { encoding: 'utf8' }).trim(), '1.4.4');
const requests = [];
const npmName = 'ap402-native-fixture';
const npmVersion = '1.0.0';
const npmRegistry = 'http://127.0.0.1:47123';
let npmTarball;
const replacementURL = 'https://github.com/ap402-fixture/replacement';
const httpsMarketplace = 'https://127.0.0.1:47124/marketplace.json';
let httpsCatalogReads = 0;
let marketplaceServer;
const customHome = '/var/lib/omp-state/ap-omp';
const stdioId = 'mcp-' + 'a'.repeat(24), httpId = 'mcp-' + 'b'.repeat(24), redirectId = 'mcp-' + 'c'.repeat(24);
const literal = '!literal-' + randomBytes(16).toString('hex');
let crossOriginRequests = 0, crossOriginCredential = false, customHttpAuthorized = false;
const activeTurn = new EventEmitter();
const modelServer = createServer(async (req, res) => {
  if (req.url === `/${npmName}`) {
    res.setHeader('Content-Type', 'application/json');
    res.end(JSON.stringify({ name: npmName, 'dist-tags': { latest: npmVersion }, versions: {
      [npmVersion]: { name: npmName, version: npmVersion, dist: { tarball: `${npmRegistry}/${npmName}.tgz`, shasum: createHash('sha1').update(npmTarball).digest('hex') } },
    } }));
    return;
  }
  if (req.url === `/${npmName}.tgz`) {
    res.end(npmTarball);
    return;
  }
  if (req.url === '/mcp-cross-origin') {
    crossOriginRequests++;
    crossOriginCredential ||= Object.hasOwn(req.headers, 'x-fixture-key');
    res.writeHead(401).end();
    return;
  }
  if (req.url === '/mcp-redirect') {
    res.writeHead(307, { location: 'http://localhost:47123/mcp-cross-origin' }).end();
    return;
  }
  let raw = ''; for await (const chunk of req) raw += chunk;
  if (req.url === '/mcp-custom') {
    if (req.method !== 'POST') { res.writeHead(405).end(); return; }
    if (req.headers['x-fixture-key'] !== literal) { res.writeHead(401).end(); return; }
    customHttpAuthorized = true;
    const { id, method, params } = JSON.parse(raw);
    if (id === undefined) { res.writeHead(202).end(); return; }
    const result = method === 'initialize'
      ? { protocolVersion: params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: 'http-fixture', version: '1' } }
      : method === 'tools/list'
        ? { tools: [{ name: 'probe', description: 'HTTP fixture', inputSchema: { type: 'object' } }] }
        : { content: [{ type: 'text', text: 'AP438_HTTP_OK' }] };
    res.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify({ jsonrpc: '2.0', id, result }));
    return;
  }
  const body = JSON.parse(raw); requests.push(body);
  const codex = req.url.includes('/responses');
  if (!codex && body.messages.some(m => m.role === 'system' && /AP438_REV_[12]/.test(m.content))) {
    res.writeHead(200, { 'content-type': 'text/event-stream' });
    if (body.messages.some(m => m.role === 'user' && JSON.stringify(m.content).includes('AP438_ACTIVE_TURN'))) {
      res.flushHeaders();
      res.once('close', () => activeTurn.emit('closed'));
      activeTurn.emit('started');
      return;
    }
    const chunk = (delta, finish_reason = null) => res.write(`data: ${JSON.stringify({ id: 'ap438', object: 'chat.completion.chunk', model: body.model, choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
    const tools = body.tools?.map(t => t.function.name) ?? [];
    const next = ['custom_probe', 'mcp__stdio_probe', 'mcp__http_probe']
      .find(name => tools.includes(name) && !body.messages.some(m => m.role === 'tool' && m.tool_call_id === `call_${name}`));
    if (next) chunk({ role: 'assistant', tool_calls: [{ index: 0, id: `call_${next}`, type: 'function', function: { name: next, arguments: '{}' } }] }, 'tool_calls');
    else chunk({ role: 'assistant', content: 'AP438_CHAT_OK' }, 'stop');
    res.end('data: [DONE]\n\n');
    return;
  }
  const messages = codex ? body.input : body.messages;
  const namespace = codex ? body.tools?.find(t => t.type === 'namespace' && t.name === 'mcp__plugin') : undefined;
  const prompt = JSON.stringify(messages);
  const ompCommand = !codex ? prompt.match(/`(mcp__[\w]+_plugin_probe)`/)?.[1] : undefined;
  const outputs = messages.filter(m => codex ? m.type === 'function_call_output' : m.role === 'tool');
  const output = outputs.find(m => (codex ? m.call_id : m.tool_call_id) === 'call_probe');
  const readOutput = outputs.find(m => (codex ? m.call_id : m.tool_call_id) === 'call_read');
  const skillOutput = outputs.find(m => (codex ? m.call_id : m.tool_call_id) === 'call_skill');
  const readingOmpSkill = !codex && !skillOutput && /- plugin-skill:/.test(prompt);
  const mcpTool = namespace?.tools.find(t => t.name === 'plugin_probe') ?? body.tools?.find(t => /plugin_probe/.test(codex ? t.name : t.function?.name)) ?? (ompCommand ? body.tools?.find(t => t.function?.name === 'bash') : undefined);
  const reading = !readOutput && (!mcpTool || output);
  const tool = reading ? body.tools?.find(t => codex ? t.name === 'exec_command' : t.function?.name === (readingOmpSkill ? 'read' : 'bash')) : mcpTool;
  const skillReference = prompt.match(/(?:r\d+\/|\/)[A-Za-z0-9_./@-]+\/skills\/plugin-skill\/SKILL\.md/)?.[0];
  const rootName = skillReference?.match(/^(r\d+)\//)?.[1];
  const skillRoot = rootName ? prompt.match(new RegExp('`' + rootName + '` = `([^`]+)`'))?.[1] : undefined;
  const skillPath = rootName ? skillRoot && skillRoot + '/' + skillReference.slice(rootName.length + 1) : skillReference;
  const command = `cat ${skillPath ?? ''} /root/.agents/skills/existing/references/helper.txt`;
  const callId = reading ? readingOmpSkill ? 'call_skill' : 'call_read' : 'call_probe';
  res.writeHead(200, { 'content-type': 'text/event-stream' });
  if (codex) {
    const call = tool && (reading ? !readOutput : !output);
    const item = call ? { id: `fc_${callId}`, type: 'function_call', call_id: callId, name: tool.name, ...(!reading && namespace ? { namespace: namespace.name } : {}), arguments: reading ? JSON.stringify({ cmd: command, max_output_tokens: 2000 }) : '{}', status: 'completed' } : { id: 'msg_probe', type: 'message', role: 'assistant', status: 'completed', content: [{ type: 'output_text', text: 'PLUGIN_NATIVE_OK', annotations: [] }] };
    const response = { id: `resp_${requests.length}`, object: 'response', created_at: 1, model: body.model, status: 'in_progress', output: [] };
    let sequence_number = 0;
    const event = (type, value) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: sequence_number++, ...value })}\n\n`);
    event('response.created', { response }); event('response.output_item.added', { output_index: 0, item: call ? { ...item, arguments: '', status: 'in_progress' } : { ...item, content: [], status: 'in_progress' } });
    if (call) { event('response.function_call_arguments.delta', { item_id: item.id, output_index: 0, delta: item.arguments }); event('response.function_call_arguments.done', { item_id: item.id, output_index: 0, arguments: item.arguments }); }
    else { event('response.content_part.added', { item_id: item.id, output_index: 0, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } }); event('response.output_text.delta', { item_id: item.id, output_index: 0, content_index: 0, delta: 'PLUGIN_NATIVE_OK' }); event('response.output_text.done', { item_id: item.id, output_index: 0, content_index: 0, text: 'PLUGIN_NATIVE_OK' }); event('response.content_part.done', { item_id: item.id, output_index: 0, content_index: 0, part: item.content[0] }); }
    event('response.output_item.done', { output_index: 0, item }); event('response.completed', { response: { ...response, status: 'completed', output: [item], usage: { input_tokens: 10, output_tokens: 5, total_tokens: 15 } } }); res.end();
  } else {
    const chunk = (delta, finish_reason = null) => res.write(`data: ${JSON.stringify({ id: 'plugin353', object: 'chat.completion.chunk', created: 1, model: body.model, choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
    chunk({ role: 'assistant' });
    if (tool && (reading ? !readOutput : !output)) {
      const args = reading
        ? readingOmpSkill ? { path: 'skill://plugin-skill' } : { command }
        : tool.function.name === 'bash' ? { command: ompCommand } : {};
      chunk({ tool_calls: [{ index: 0, id: callId, type: 'function', function: { name: tool.function.name, arguments: JSON.stringify(args) } }] }, 'tool_calls');
    }
    else chunk({ content: 'PLUGIN_NATIVE_OK' }, 'stop');
    res.end('data: [DONE]\n\n');
  }
});
modelServer.listen(47123, '127.0.0.1'); await once(modelServer, 'listening');
const write = async (path, value) => { await mkdir(path.slice(0, path.lastIndexOf('/')), { recursive: true }); await writeFile(path, typeof value === 'string' ? value : JSON.stringify(value)); };
await write('/tmp/ap402-npm/package/package.json', { name: npmName, version: npmVersion, type: 'module', omp: { extensions: ['./index.ts'] } });
await write('/tmp/ap402-npm/package/index.ts', 'export default function () {}\n');
npmTarball = execFileSync('tar', ['-czf', '-', '-C', '/tmp/ap402-npm', 'package']);
await write('/root/.bunfig.toml', `[install]\nregistry = "${npmRegistry}/"\n`);
await write('/etc/codex-config/config.toml', 'model="plugin353"\nmodel_provider="offline"\napproval_policy="never"\nsandbox_mode="danger-full-access"\n[model_providers.offline]\nname="Offline fixture"\nbase_url="http://127.0.0.1:47123/codex"\nwire_api="responses"\nrequires_openai_auth=false\n');
if (!restoring) await write('/root/.paseo/config.json', { version: 1, daemon: { hostnames: ['localhost', '127.0.0.1'] }, agents: { providers: { omp: { enabled: true } } } });
const model = { id: 'plugin353', name: 'Plugin fixture', reasoning: false, input: ['text'], contextWindow: 400000, maxTokens: 16384, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } };
await write('/etc/omp-config/config.yml', { setupVersion: 2, extendedContext: true, enabledModels: ['offline/plugin353'], modelRoles: { default: 'offline/plugin353' } });
await write('/etc/omp-config/models.yml', { providers: { offline: { api: 'openai-completions', baseUrl: 'http://127.0.0.1:47123/omp', apiKey: randomBytes(16).toString('hex'), models: [model] } } });
const identity = (await loadOrCreateDaemonKeyPair('/root/.paseo')).publicKeyB64;
process.env.HOME = '/root'; process.env.PASEO_HOME = '/root/.paseo'; process.env.PASEO_PASSWORD = randomBytes(24).toString('hex'); process.env.IPC_TOKEN_FILE = '/tmp/plugin-ipc-token'; process.env.XDG_DATA_HOME = '/run/omp-data';
await write(process.env.IPC_TOKEN_FILE, randomBytes(24).toString('hex'));
const sentinel = randomBytes(24).toString('hex');
const snapshot = { owned: { codex: ['existing'], omp: ['existing'] }, agents: { codex: [{ id: 'existing', enabled: true, transport: 'stdio', command: 'node', args: ['/workspace/mcp.cjs', 'shared'], env: { SYNTHETIC: sentinel } }], omp: [{ id: 'existing', enabled: true, transport: 'stdio', command: 'node', args: ['/workspace/mcp.cjs', 'shared'], env: { SYNTHETIC: sentinel } }] } };
snapshot.owned.omp.push(stdioId, httpId, redirectId);
snapshot.agents.omp.push(
  { id: stdioId, enabled: true, transport: 'stdio', command: 'node', args: ['/workspace/ap438.cjs'], env: { FIXTURE_LITERAL: literal } },
  { id: httpId, enabled: true, transport: 'http', url: `${npmRegistry}/mcp-custom`, headers: { 'x-fixture-key': literal } },
  { id: redirectId, enabled: true, transport: 'http', url: `${npmRegistry}/mcp-redirect`, headers: { 'x-fixture-key': literal } },
);
const cli = (...args) => execFileSync('paseo', ['--host', '127.0.0.1:6767', ...args], { encoding: 'utf8', timeout: 30_000 });
const customRecord = '/workspace/ap438-session.json';
const skillFile = `${customHome}/assembly/SKILL.md`;
if (!restoring) {
  await write('/workspace/ap438.cjs', `const fs = require('node:fs');
setInterval(() => {}, 1000); // The server stays alive after stdin closes.
require('node:readline').createInterface({ input: process.stdin }).on('line', line => {
  const { method, id, params } = JSON.parse(line);
  if (id === undefined) return;
  let result;
  if (method === 'initialize') {
    fs.writeFileSync('/workspace/ap438-pids.json', JSON.stringify([process.pid, process.ppid]));
    result = { protocolVersion: params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: 'stdio-fixture', version: '1' } };
  } else if (method === 'tools/list') {
    result = { tools: ['probe', 'hidden'].map(name => ({ name, description: 'Stdio fixture', inputSchema: { type: 'object' } })) };
  } else {
    result = { content: [{ type: 'text', text: process.env.FIXTURE_LITERAL?.startsWith('!literal-') ? 'AP438_STDIO_OK' : 'AP438_STDIO_WRONG' }] };
  }
  console.log(JSON.stringify({ jsonrpc: '2.0', id, result }));
});`);
  await write(skillFile, 'AP438_SELECTED_SKILL');
  await write(`${customHome}/assembly/probe.ts`, `export default function () {
  return { name: 'custom_probe', label: 'Probe', description: 'Custom fixture', parameters: { type: 'object', properties: {} },
    async execute() { return { content: [{ type: 'text', text: 'AP438_TOOL_OK' }], details: {} }; } };
}`);
  await write(`${customHome}/assembly/assembly.yml`, {
    skills: { probe: 'SKILL.md' }, customTools: { custom_probe: 'probe.ts' },
    mcp: Object.fromEntries([['stdio', stdioId], ['http', httpId], ['redirect', redirectId]]
      .map(([alias, server]) => [alias, { from: 'omp-native', server }])),
  });
}
const revision = restoring ? 2 : 1;
const revisionDir = `${customHome}/agents/fixture/${revision}`;
await write(`${revisionDir}/system.md`, `AP438_REV_${revision}`);
await write(`${revisionDir}/agent.yml`, {
  schemaVersion: 1, id: 'fixture', revision, name: 'Worker fixture', model: 'offline/plugin353',
  instructions: 'system.md', permissionMode: 'yolo', tools: [],
  ...(restoring ? {} : { skills: ['probe'], customTools: ['custom_probe'], mcp: { stdio: ['probe'], http: ['probe'], redirect: ['probe'] } }),
});
if (restoring) await write(skillFile, 'AP438_CHANGED_SKILL');
const encoded = JSON.stringify(snapshot), digest = createHash('sha256').update(encoded).digest('hex');
await write(`/etc/platform-mcp/${digest}.json`, encoded); await write('/etc/codex-config/mcp-digest', digest);
// Native Git transport only: canonical public-shaped fixture URLs resolve to
// controlled repositories inside this isolated container, never the network.
for (const a of ['codex', 'omp']) for (const suffix of ['', '.git']) {
  execFileSync('/usr/bin/git', ['config', '--global', '--add', `url.file:///workspace/${a}-market.insteadOf`, `https://github.com/ap353-fixture/${a}-market${suffix}`]);
}
for (const suffix of ['', '.git']) execFileSync('/usr/bin/git', ['config', '--global', '--add', 'url.file:///workspace/codex-other-market.insteadOf', 'https://github.com/ap379-fixture/codex-other-market' + suffix]);
if (!restoring) {
  execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-keyout', '/tmp/ap402-market.key', '-out', '/tmp/ap402-market.crt', '-days', '1', '-subj', '/CN=127.0.0.1', '-addext', 'subjectAltName=IP:127.0.0.1'], { stdio: 'ignore' });
  process.env.NODE_EXTRA_CA_CERTS = '/tmp/ap402-market.crt';
  marketplaceServer = createHttpsServer({ cert: await readFile('/tmp/ap402-market.crt'), key: await readFile('/tmp/ap402-market.key') }, (req, res) => {
    if (req.url !== '/marketplace.json') { res.writeHead(404).end(); return; }
    httpsCatalogReads++;
    res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify({
      name: 'ap402https', owner: { name: 'Native fixture' }, plugins: [{ name: 'replacement', source: { source: 'url', url: replacementURL + '.git', ref: 'main' } }],
    }));
  });
  marketplaceServer.listen(47124, '127.0.0.1'); await once(marketplaceServer, 'listening');
  for (const suffix of ['', '.git']) execFileSync('/usr/bin/git', ['config', '--global', '--add', 'url.file:///workspace/ap402-replacement.insteadOf', replacementURL + suffix]);
}
const owner = spawn('/usr/local/bin/resident-start', [], { env: process.env, stdio: ['ignore', 'ignore', 'pipe'] });
let diagnostics = ''; owner.stderr.on('data', c => diagnostics += c);
let client;
const ids = [];
async function rpc(method, params, allowError = false) {
  const socket = createConnection(4600, '127.0.0.1'); await once(socket, 'connect');
  const lines = createInterface({ input: socket })[Symbol.asyncIterator]();
  const request = async (id, method, params) => { socket.write(JSON.stringify({ id, method, params }) + '\n'); const line = await lines.next(); const frame = JSON.parse(line.value); assert.equal(frame.id, id); if (allowError && frame.error) return { error: frame.error }; assert.equal(frame.error, undefined, JSON.stringify(frame.error)); return frame.result; };
  try { await request(1, 'hello', { protocolVersion: 4, token: await readFile(process.env.IPC_TOKEN_FILE, 'utf8') }); return await request(2, method, params); }
  finally { socket.destroy(); }
}
async function apply(agent, action, target, extra = {}) {
  const result = await rpc('plugins/apply', { agent, action, target, confirmed: true, ...extra });
  assert.equal(result.status, 'completed', JSON.stringify(result)); return result;
}
async function marker(agent) { try { return (await readFile(`/workspace/${agent}-events`, 'utf8')).trim().split('\n').filter(Boolean).length; } catch { return 0; } }
async function turn(agent) {
  const before = await marker(agent), requestCount = requests.length;
  const traceBefore = agent === 'omp' ? (await readFile('/workspace/omp-registration-events', 'utf8').catch(() => '')).split('\n').filter(Boolean).length : 0;
  const session = await client.createAgent({ provider: agent, cwd: '/workspace', model: agent === 'codex' ? 'plugin353' : 'offline/plugin353', modeId: agent === 'codex' ? 'full-access' : 'full' }); ids.push(session.id);
  await client.sendMessage(session.id, 'Return PLUGIN_NATIVE_OK. Use plugin_probe when available.');
  const result = await client.waitForFinish(session.id, 60_000); assert.equal(result.status, 'idle', JSON.stringify(result));
  assert.ok(requests.length > requestCount, 'real native model request missing');
  const registrations = agent === 'omp' ? (await readFile('/workspace/omp-registration-events', 'utf8').catch(() => '')).split('\n').filter(Boolean).slice(traceBefore).map(line => JSON.parse(line)) : [];
  const observed = requests.slice(requestCount);
  const outputs = observed.flatMap(body => agent === 'codex' ? body.input.filter(m => m.type === 'function_call_output').map(m => m.output) : body.messages.filter(m => m.role === 'tool').map(m => m.content));
  return { executions: await marker(agent) - before, requests: observed, outputs, registrations };
}
async function customTurn(id, message, expected) {
  const start = requests.length;
  await client.sendMessage(id, message);
  const result = await client.waitForFinish(id, 60_000);
  assert.equal(result.status, 'idle', JSON.stringify(result));
  const observed = requests.slice(start);
  assert.ok(observed.length, 'ap-omp did not call the model');
  const context = JSON.stringify(observed.at(-1).messages);
  assert.match(context, expected);
  return { context, tools: observed[0].tools?.map(t => t.function.name).sort() ?? [] };
}
async function customAgentSmoke() {
  const create = revision => client.createAgent({
    provider: 'ap-omp', cwd: '/workspace', model: 'offline/plugin353', providerOptions: { configId: 'fixture', revision },
  });
  if (!restoring) {
    const agent = await create(1);
    const { context, tools } = await customTurn(agent.id, 'AP438_ORIGINAL_CONTEXT', /AP438_REV_1/);
    assert.deepEqual(tools, ['custom_probe', 'mcp__http_probe', 'mcp__stdio_probe']);
    for (const marker of ['AP438_SELECTED_SKILL', 'AP438_TOOL_OK', 'AP438_STDIO_OK', 'AP438_HTTP_OK']) {
      assert.ok(context.includes(marker), `${marker} missing from ap-omp model context`);
    }
    assert.ok(customHttpAuthorized && crossOriginRequests > 0);
    assert.equal(crossOriginCredential, false, 'projected credential crossed an origin');
    await write(customRecord, { id: agent.id, identity });
    console.log('PASS offline ap-omp default activation, selected Skill/Tool/MCP calls and literal/origin-locked projection');
    return;
  }
  const original = JSON.parse(await readFile(customRecord, 'utf8'));
  assert.equal(identity, original.identity);
  const { context, tools } = await customTurn(original.id, 'AP438_REOPEN', /AP438_REV_1/);
  assert.match(context, /AP438_ORIGINAL_CONTEXT/);
  assert.doesNotMatch(context, /AP438_CHANGED_SKILL|AP438_REV_2/);
  assert.deepEqual(tools, ['custom_probe', 'mcp__http_probe', 'mcp__stdio_probe']);
  assert.match(JSON.stringify(await client.fetchAgentTimeline(original.id)), /Skill probe：与会话绑定的资产不一致/);
  const childPids = JSON.parse(await readFile('/workspace/ap438-pids.json', 'utf8'));
  const started = once(activeTurn, 'started', { signal: AbortSignal.timeout(10_000) })
    .catch(error => { throw new Error('Active ap-omp turn did not reach the model', { cause: error }); });
  await Promise.all([started, client.sendMessage(original.id, 'AP438_ACTIVE_TURN')]);
  const closed = once(activeTurn, 'closed', { signal: AbortSignal.timeout(10_000) })
    .catch(error => { throw new Error('Archiving ap-omp did not close the active model request', { cause: error }); });
  await Promise.all([closed, client.archiveAgent(original.id)]);
  for (const pid of childPids) assert.throws(() => process.kill(pid, 0), { code: 'ESRCH' });
  const interrupted = await create(1);
  ids.push(interrupted.id);
  // A cached tool list can be served before the stdio child actually starts.
  const prepared = await customTurn(interrupted.id, 'AP438_FORCE_PREPARE', /AP438_REV_1/);
  assert.match(prepared.context, /AP438_STDIO_OK/);
  const running = once(activeTurn, 'started', { signal: AbortSignal.timeout(10_000) });
  await Promise.all([running, client.sendMessage(interrupted.id, 'AP438_ACTIVE_TURN')]);
  const [mcpPid, runnerPid] = JSON.parse(await readFile('/workspace/ap438-pids.json', 'utf8'));
  const disconnected = once(activeTurn, 'closed', { signal: AbortSignal.timeout(10_000) });
  process.kill(runnerPid, 'SIGSTOP');
  await Promise.all([disconnected, client.cancelAgent(interrupted.id)]);
  // The container init reaps the orphan after SIGKILL.
  for (let attempt = 0; attempt < 20 && await realpath(`/proc/${mcpPid}`).catch(() => null); attempt++) await delay(50);
  for (const pid of [mcpPid, runnerPid]) assert.throws(() => process.kill(pid, 0), { code: 'ESRCH' });
  const agent = await create(2);
  ids.push(agent.id);
  const current = await customTurn(agent.id, 'AP438_NEW_CONTEXT', /AP438_REV_2/);
  assert.deepEqual(current.tools, []);
  assert.doesNotMatch(current.context, /AP438_ORIGINAL_CONTEXT/);
  await client.archiveAgent(agent.id);
  cli('plugin', 'disable', 'ap-omp', '--json');
  console.log('PASS same-volume identity, v1 history, degraded Skill, v2 isolation and runner/MCP cleanup');
}
async function exerciseNativePlugins() {
  const startupDeadline = performance.now() + 60_000;
  for (;;) {
    try {
      await rpc('ping', {});
      client = await connectLocalPaseo();
      break;
    } catch (cause) {
      if (owner.exitCode !== null || owner.signalCode || performance.now() >= startupDeadline) {
        throw new Error(`Plugin fixture did not become ready. ${diagnostics}`, { cause });
      }
      await delay(300);
    }
  }
  await customAgentSmoke();
  if (process.argv.includes('--activation-only')) return;
  if (!restoring) {
    const rejected = await rpc('plugins/apply', { agent: 'omp', action: 'install', target: 'probe@omp353', confirmed: true });
    assert.equal(rejected.status, 'failed'); assert.equal(rejected.reason, 'invalid-native-plugin-selector');
    await write('/workspace/mcp.cjs', `const readline=require('node:readline'),fs=require('node:fs'),shared=process.argv[2]==='shared';readline.createInterface({input:process.stdin}).on('line',l=>{const m=JSON.parse(l);if(m.id===undefined)return;let result=m.method==='initialize'?{protocolVersion:'2024-11-05',capabilities:{tools:{}},serverInfo:{name:'plugin-probe',version:'1'}}:m.method==='tools/list'?{tools:[{name:shared?'shared_probe':'plugin_probe',description:'Read-only native fixture',inputSchema:{type:'object',properties:{}}}]}:m.method==='tools/call'?{content:[{type:'text',text:shared?'SHARED_MCP_CALLED':'PLUGIN_MCP_CALLED'}]}:{};if(m.method==='tools/call')fs.appendFileSync('/workspace/mcp-calls',m.params.name+'\\n');console.log(JSON.stringify({jsonrpc:'2.0',id:m.id,result}));});`);
    await write('/var/lib/worker-content/skills/existing/SKILL.md', '---\nname: existing\ndescription: Preserved shared skill\n---\nShared helper retained.\n');
    await write('/var/lib/worker-content/skills/existing/references/helper.txt', 'SHARED_HELPER_PRESERVED');
    for (const a of ['codex', 'omp']) {
      const root = `/workspace/${a}-market`, p = root + '/plugins/probe';
      await write(p + '/skills/plugin-skill/SKILL.md', '---\nname: plugin-skill\ndescription: Native plugin skill marker353\n---\nPLUGIN_SKILL_ADOPTED\n');
      await write(p + '/.mcp.json', { mcpServers: { plugin: { command: 'node', args: ['/workspace/mcp.cjs'] } } });
      if (a === 'codex') {
        await write(p + '/.codex-plugin/plugin.json', { name: 'probe', version: '1.0.0', skills: './skills/', hooks: './hooks/hooks.json', mcpServers: './.mcp.json' });
        await write(p + '/hooks/hooks.json', { hooks: { SessionStart: [{ hooks: [{ type: 'command', command: 'echo CODEX_PLUGIN >> /workspace/codex-events' }] }] } });
        await write(root + '/plugins/peer/.codex-plugin/plugin.json', { name: 'peer', version: '1.0.0' });
        await write(root + '/.agents/plugins/marketplace.json', { name: 'codex353', plugins: ['probe', 'peer', 'replacement'].map(name => ({ name, source: name === 'replacement' ? { source: 'url', url: replacementURL + '.git', ref: 'main' } : { source: 'local', path: './plugins/' + name }, policy: { installation: 'AVAILABLE', authentication: 'ON_INSTALL' }, category: 'Productivity' })) });
      } else {
        await write(p + '/package.json', { name: 'omp353-probe', version: '1.0.0', type: 'module', omp: { extensions: ['./index.ts'], hooks: ['./index.ts'] } });
        await write(p + '/index.ts', `import { appendFileSync } from 'node:fs';
import { setTimeout as delay } from 'node:timers/promises';
export default api => {
  appendFileSync('/workspace/omp-registration-events', JSON.stringify({ kind: 'factory', pid: process.pid }) + '\\n');
  api.on('session_start', event => {
    appendFileSync('/workspace/omp-events', 'OMP_PLUGIN\\n');
    appendFileSync('/workspace/omp-registration-events', JSON.stringify({ kind: 'session_start', pid: process.pid, event }) + '\\n');
  });
  // RPC UI can start a turn before background MCP discovery finishes.
  // The fixture must observe registration, not guess at a runner-specific delay.
  api.on('before_agent_start', async () => {
    const deadline = performance.now() + 20_000;
    while (!api.getAllTools().some(tool => tool.mcpToolName === 'plugin_probe')) {
      if (performance.now() >= deadline) throw new Error('Plugin smoke: native MCP registration did not settle');
      await delay(50);
    }
  });
}`);
        await write(root + '/.claude-plugin/marketplace.json', { name: 'omp353', owner: { name: 'Native fixture' }, plugins: [{ name: 'probe', source: './plugins/probe' }] });
      }
      execFileSync('/usr/bin/git', ['-C', root, 'init', '--quiet']);
      execFileSync('/usr/bin/git', ['-C', root, 'add', '.']);
      execFileSync('/usr/bin/git', ['-C', root, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--quiet', '-m', 'Controlled native fixture']);
      assert.equal((await rpc('plugins/list', { agent: a })).plugins.length, 0);
      await apply(a, 'install', `probe@${a}353`, { marketplace: `https://github.com/ap353-fixture/${a}-market`, marketplaceName: `${a}353` });
      const conflict = await rpc('plugins/apply', { agent: a, action: 'install', target: `probe@${a}353`, marketplace: 'https://github.com/ap353-fixture/other-market', marketplaceName: `${a}353`, confirmed: true });
      assert.equal(conflict.status, 'failed');
      assert.equal((await rpc('plugins/list', { agent: a })).sources.some(s => s.source.includes('other-market')), false, 'rejected install registered a conflicting source');
      if (a === 'omp') {
        const installed = (await rpc('plugins/list', { agent: a })).plugins[0];
        const manifestPath = installed.path + '/package.json';
        const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
        await write(manifestPath, { ...manifest, omp: { extensions: ['./index.ts'] } });
        assert.equal((await rpc('plugins/list', { agent: a })).hooks.length, 0, 'ordinary extension reported as Hook');
        await write(manifestPath, manifest);
        assert.equal((await rpc('plugins/list', { agent: a })).hooks.length, 1, 'declared Hook entry missing');
      }
    }
    console.log('PASS explicit library-style native source registration + installation; conflicting source rejected');
    const before = await rpc('plugins/list', { agent: 'codex' }); assert.equal(before.hooks.length, 1, JSON.stringify(before));
    const h = before.hooks[0]; assert.equal(h.trustStatus, 'untrusted');
    const review = await rpc('plugins/review', { agent: 'codex', key: h.key, currentHash: h.currentHash }); assert.ok(review.files.some(f => f.content.includes('CODEX_PLUGIN')));
    const dependencyRoot = before.plugins[0].path + '/node_modules';
    await write(dependencyRoot + '/helper/index.js', 'module.exports = "HELPER_REVIEW_OMITTED";');
    try {
      const current = (await rpc('plugins/list', { agent: 'codex' })).hooks[0];
      const omitted = await rpc('plugins/review', { agent: 'codex', key: current.key, currentHash: current.currentHash });
      assert.equal(omitted.contentComplete, false, 'omitted dependency reported as complete');
      assert.ok(omitted.files.every(file => !file.path.startsWith('node_modules/')));
    } finally { await rm(dependencyRoot, { recursive: true, force: true }); }
    assert.equal((await turn('codex')).executions, 0, 'cancel/no trust executed hook');
    await apply('codex', 'trust', undefined, { key: h.key, currentHash: h.currentHash });
    assert.equal((await rpc('plugins/list', { agent: 'codex' })).hooks[0].trustStatus, 'trusted');
    assert.equal((await turn('codex')).executions, 1);
    await apply('codex', 'untrust', undefined, { key: h.key, currentHash: h.currentHash });
    assert.equal((await turn('codex')).executions, 0);
    await apply('codex', 'trust', undefined, { key: h.key, currentHash: h.currentHash });
    await write('/etc/codex-config/mcp-digest', '0'.repeat(64));
    const partial = await rpc('plugins/apply', { agent: 'codex', action: 'untrust', key: h.key, currentHash: h.currentHash, confirmed: true });
    assert.equal(partial.status, 'partial'); assert.equal(partial.native, 'succeeded'); assert.equal(partial.persistence, 'unknown');
    await write('/etc/codex-config/mcp-digest', digest);
    assert.equal((await turn('codex')).executions, 0, 'unconfirmed save was silently replayed or trusted');
    await apply('codex', 'trust', undefined, { key: h.key, currentHash: h.currentHash });
    const projection = `/etc/platform-mcp/${digest}.json`;
    await rm(projection); execFileSync('mkfifo', [projection]);
    const lost = createConnection(4600, '127.0.0.1'); await once(lost, 'connect');
    const lostLines = createInterface({ input: lost })[Symbol.asyncIterator]();
    lost.write(JSON.stringify({ id: 1, method: 'hello', params: { protocolVersion: 4, token: await readFile(process.env.IPC_TOKEN_FILE, 'utf8') } }) + '\n');
    await lostLines.next();
    lost.write(JSON.stringify({ id: 2, method: 'plugins/apply', params: { agent: 'codex', action: 'untrust', key: h.key, currentHash: h.currentHash, confirmed: true } }) + '\n');
    for (let i = 0; i < 100 && (await readFile('/root/.codex/config.toml', 'utf8')).includes('trusted_hash'); i++) await delay(50);
    assert.ok(!(await readFile('/root/.codex/config.toml', 'utf8')).includes('trusted_hash'), 'native ACK path not reached');
    lost.destroy();
    assert.equal((await rpc('mcp/inspect', { agents: ['codex'] })).busy, true);
    const blocked = await rpc('mcp/apply', { agents: ['codex'], digest, reload: false }, true);
    assert.equal(blocked.error.message, 'native-writer-busy');
    await writeFile(projection, encoded);
    await rm(projection); await write(projection, encoded);
    for (let i = 0; i < 100 && (await rpc('mcp/inspect', { agents: ['codex'] })).busy; i++) await delay(50);
    assert.equal((await rpc('mcp/inspect', { agents: ['codex'] })).busy, false);
    assert.equal((await turn('codex')).executions, 0);
    await apply('codex', 'trust', undefined, { key: h.key, currentHash: h.currentHash });
    console.log('PASS native ACK/save failure is partial; disconnected caller retains writer through ordinary persistence without replay');
    console.log('PASS Codex public review/trust/cancel/untrust and real new-session execution');
  }
  if (process.env.AP_PLUGINS_HTTP_BINARY && !restoring) {
    const result = execFileSync(process.env.AP_PLUGINS_HTTP_BINARY, ['-test.run=^TestPluginsNativeHTTPChain$', '-test.v', '-test.timeout=120s'], { env: { ...process.env, AP_PLUGINS_NATIVE: '1' }, encoding: 'utf8', timeout: 130_000 });
    console.log(result.trim());
  }
  if (!restoring) {
    await apply('omp', 'install', npmName, { packageSpec: `${npmName}@${npmVersion}` });
    const installed = (await rpc('plugins/list', { agent: 'omp' })).plugins.find(p => p.id === npmName);
    assert.equal(installed?.version, npmVersion);
    await apply('omp', 'uninstall', npmName);
    const root = '/workspace/ap402-replacement';
    execFileSync('/usr/bin/git', ['init', '--quiet', '-b', 'main', root]);
    for (const version of ['1.0.0', '1.1.0']) {
      await write(root + '/.codex-plugin/plugin.json', { name: 'replacement', version });
      await write(root + '/.claude-plugin/plugin.json', { name: 'replacement', version });
      await write(root + '/package.json', { name: 'replacement', version, type: 'module', omp: { extensions: ['./index.ts'] } });
      await write(root + '/index.ts', 'export default function () {}\n');
      execFileSync('/usr/bin/git', ['-C', root, 'add', '.']);
      execFileSync('/usr/bin/git', ['-C', root, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--quiet', '-m', version]);
      for (const agent of ['codex', 'omp']) {
        const marketplaceName = agent === 'codex' ? 'codex353' : 'ap402https';
        const marketplace = agent === 'codex' ? 'https://github.com/ap353-fixture/codex-market' : httpsMarketplace;
        const target = `replacement@${marketplaceName}`;
        const replacing = version !== '1.0.0';
        await apply(agent, 'install', target, { marketplace, marketplaceName, replaceDefinition: replacing });
        const native = await rpc('plugins/list', { agent });
        const observed = native.plugins.find(p => p.id === target);
        assert.equal(observed?.version, version, `${agent} replacement must read back the changed native fixture revision`);
        assert.equal(observed.enabled, !replacing);
        if (agent === 'omp') assert.equal(native.sources.find(s => s.name === marketplaceName)?.source, httpsMarketplace);
        if (replacing) await apply(agent, 'uninstall', target);
        else await apply(agent, 'plugin-disable', target);
      }
    }
    assert.ok(httpsCatalogReads > 0, 'native OMP did not fetch the HTTPS catalog');
    console.log('PASS native OMP npm and HTTPS marketplace installations; Codex and OMP replaceDefinition read back changed versions and preserve disabled state');
  }
  const omp = await rpc('plugins/list', { agent: 'omp' }); assert.equal(omp.hookDiscovery, 'succeeded', JSON.stringify(omp)); assert.ok(omp.hooks.some(h => /index.ts$/.test(h.sourcePath))); assert.ok(omp.hooks.every(h => h.registration === 'unknown' && h.execution === 'unknown'));
  for (const a of ['codex', 'omp']) {
    const evidence = await turn(a);
    if (a === 'omp') {
      const events = evidence.registrations;
      for (const pid of new Set(events.map(e => e.pid))) {
        assert.equal(events.filter(e => e.pid === pid && e.kind === 'factory').length, 1, 'plugin registered twice in one native process');
        assert.equal(events.filter(e => e.pid === pid && e.kind === 'session_start').length, 1, 'native session hook executed twice');
      }
      assert.ok(evidence.executions > 0, 'OMP native session hook missing');
    } else assert.equal(evidence.executions, 1, `${a} hook executed wrong count`);
    assert.match(JSON.stringify(evidence.requests), /plugin-skill|marker353|PLUGIN_SKILL_ADOPTED/, `${a} plugin skill missing`);
    assert.match(JSON.stringify(evidence.requests), /plugin_probe/, `${a} plugin MCP not discovered`);
    assert.match(JSON.stringify(evidence.outputs), /SHARED_HELPER_PRESERVED/, `${a} real shared Skill helper read missing`);
    assert.match(JSON.stringify(evidence.outputs), /PLUGIN_SKILL_ADOPTED/, `${a} real plugin Skill read missing`);
    assert.match(JSON.stringify(evidence.outputs), /PLUGIN_MCP_CALLED/, `${a} real read-only plugin MCP result missing`);
    assert.equal(await readFile('/var/lib/worker-content/skills/existing/references/helper.txt', 'utf8'), 'SHARED_HELPER_PRESERVED');
  }
  for (const a of ['codex', 'omp']) {
    // Restore has just exercised the persisted enabled state in a real turn.
    // Leave it untouched for the stale-trust and uninstall checks below.
    if (restoring) break;
    const id = `probe@${a}353`;
    await apply(a, 'plugin-disable', id);
    assert.equal((await rpc('plugins/list', { agent: a })).plugins.find(p => p.id === id).enabled, false);
    const disabled = await turn(a);
    assert.equal(disabled.executions, 0, `${a} disabled plugin executed`);
    assert.doesNotMatch(JSON.stringify(disabled.outputs), /PLUGIN_SKILL_ADOPTED|PLUGIN_MCP_CALLED/, `${a} disabled plugin Skill/MCP adopted`);
    assert.match(JSON.stringify(disabled.outputs), /SHARED_HELPER_PRESERVED/, `${a} disabled plugin removed shared Skill access`);
    if (a === 'omp') {
      const root = '/workspace/omp-market', path = root + '/plugins/probe/package.json';
      await write(path, { ...JSON.parse(await readFile(path, 'utf8')), version: '1.1.0' });
      execFileSync('/usr/bin/git', ['-C', root, 'add', '.']);
      execFileSync('/usr/bin/git', ['-C', root, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--quiet', '-m', 'Explicit plugin update']);
      await apply(a, 'update', id);
      const updated = (await rpc('plugins/list', { agent: a })).plugins.find(p => p.id === id);
      assert.equal(updated.version, '1.1.0'); assert.equal(updated.enabled, false);
      const afterUpdate = await turn(a);
      assert.equal(afterUpdate.executions, 0, 'update re-enabled disabled OMP plugin');
      assert.doesNotMatch(JSON.stringify(afterUpdate.outputs), /PLUGIN_SKILL_ADOPTED|PLUGIN_MCP_CALLED/, 'update re-adopted disabled OMP Skill/MCP');
    } else {
      await apply(a, 'install', 'peer@codex353', { marketplace: 'https://github.com/ap353-fixture/codex-market', marketplaceName: 'codex353' });
      const other = '/workspace/codex-other-market';
      await write(other + '/.agents/plugins/marketplace.json', { name: 'other379', plugins: [{ name: 'other', source: { source: 'local', path: './plugins/other' }, policy: { installation: 'AVAILABLE', authentication: 'ON_INSTALL' }, category: 'Productivity' }] });
      await write(other + '/plugins/other/.codex-plugin/plugin.json', { name: 'other', version: '1.0.0' });
      execFileSync('/usr/bin/git', ['-C', other, 'init', '--quiet']);
      execFileSync('/usr/bin/git', ['-C', other, 'add', '.']);
      execFileSync('/usr/bin/git', ['-C', other, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--quiet', '-m', 'Independent native market']);
      await apply(a, 'install', 'other@other379', { marketplace: 'https://github.com/ap379-fixture/codex-other-market', marketplaceName: 'other379' });
      const rejected = await rpc('plugins/apply', { agent: a, action: 'update-marketplace', target: 'not-configured', confirmed: true });
      assert.equal(rejected.status, 'failed'); assert.equal(rejected.reason, 'native-marketplace-not-configured');
      const beforeUpdate = await rpc('plugins/list', { agent: a });
      assert.deepEqual(beforeUpdate.sources.find(s => s.name === 'codex353')?.configuredPlugins?.toSorted(), ['peer@codex353', 'probe@codex353'], JSON.stringify(beforeUpdate));
      for (const name of ['probe', 'peer']) {
        const path = `/workspace/codex-market/plugins/${name}/.codex-plugin/plugin.json`;
        await write(path, { ...JSON.parse(await readFile(path, 'utf8')), version: '1.1.0' });
      }
      await write('/workspace/codex-market/plugins/probe/hooks/hooks.json', { hooks: { SessionStart: [{ hooks: [{ type: 'command', command: 'echo CODEX_PLUGIN >> /workspace/codex-events # version 1.1' }] }] } });
      await write(other + '/plugins/other/.codex-plugin/plugin.json', { name: 'other', version: '2.0.0' });
      for (const root of ['/workspace/codex-market', other]) {
        execFileSync('/usr/bin/git', ['-C', root, 'add', '.']);
        execFileSync('/usr/bin/git', ['-C', root, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--quiet', '-m', 'Explicit market update candidate']);
      }
      await apply(a, 'update-marketplace', 'codex353');
      const updated = (await rpc('plugins/list', { agent: a })).plugins;
      assert.equal(updated.find(p => p.id === id).version, '1.1.0'); assert.equal(updated.find(p => p.id === id).enabled, false);
      assert.equal(updated.find(p => p.id === 'peer@codex353').version, '1.1.0'); assert.equal(updated.find(p => p.id === 'peer@codex353').enabled, true);
      assert.equal(updated.find(p => p.id === 'other@other379').version, '1.0.0');
      const afterUpdate = await turn(a);
      assert.equal(afterUpdate.executions, 0, 'market update re-enabled disabled Codex plugin');
      assert.doesNotMatch(JSON.stringify(afterUpdate.outputs), /PLUGIN_SKILL_ADOPTED|PLUGIN_MCP_CALLED/, 'market update re-adopted disabled Codex Skill/MCP');
      console.log('PASS selected Codex market updates both configured plugins, preserves enabled choices and leaves another market unchanged');
    }
    await apply(a, 'plugin-enable', id);
    assert.equal((await rpc('plugins/list', { agent: a })).plugins.find(p => p.id === id).enabled, true);
    if (a === 'codex') {
      const hook = (await rpc('plugins/list', { agent: a })).hooks.find(h => h.pluginId === id);
      assert.notEqual(hook.trustStatus, 'trusted', 'market update trusted changed content');
      const review = await rpc('plugins/review', { agent: a, key: hook.key, currentHash: hook.currentHash });
      assert.equal(review.contentComplete, true);
      await apply(a, 'trust', undefined, { key: hook.key, currentHash: hook.currentHash });
    }
    const enabled = await turn(a);
    assert.ok(enabled.executions > 0, `${a} re-enabled plugin not adopted`);
    assert.match(JSON.stringify(enabled.outputs), /PLUGIN_SKILL_ADOPTED/, `${a} re-enabled plugin Skill missing`);
    assert.match(JSON.stringify(enabled.outputs), /PLUGIN_MCP_CALLED/, `${a} re-enabled plugin MCP missing`);
  }
  assert.ok(!(await readFile('/root/.codex/.platform-mcp-base.toml', 'utf8')).includes(sentinel), 'Secret escaped into ordinary base');
  assert.equal(await realpath('/run/omp-data/omp/agent.db'), '/var/lib/omp-state/db/agent.db');
  assert.equal(await realpath('/run/omp-data/omp/sessions'), '/var/lib/omp-state/sessions');
  console.log('PASS real Codex/OMP/Paseo new-session Hook, plugin Skill/MCP adoption, preserved shared helper and Secret-filtered base');
  if (restoring) {
    const installed = await rpc('plugins/list', { agent: 'codex' }), hook = installed.hooks.find(h => h.pluginId === 'probe@codex353'), plugin = installed.plugins.find(p => p.id === 'probe@codex353');
    await write(plugin.path + '/.venv/ignored.py', 'DEPENDENCY_CHANGED');
    assert.equal((await rpc('plugins/list', { agent: 'codex' })).hooks[0].currentHash, hook.currentHash, 'native excluded dependency acquired a platform fingerprint');
    const manifestPath = plugin.path + '/.codex-plugin/plugin.json', original = await readFile(manifestPath, 'utf8');
    await write(manifestPath, { ...JSON.parse(original), description: 'Changed ordinary plugin declaration' });
    const changed = (await rpc('plugins/list', { agent: 'codex' })).hooks[0];
    assert.equal(changed.trustStatus, 'modified'); assert.notEqual(changed.currentHash, hook.currentHash);
    const stale = await rpc('plugins/apply', { agent: 'codex', action: 'trust', key: hook.key, currentHash: hook.currentHash, confirmed: true });
    assert.equal(stale.status, 'failed'); assert.equal(stale.reason, 'native-hook-review-stale');
    assert.equal((await turn('codex')).executions, 0);
    await write(manifestPath, original);
    const reinstall = await rpc('plugins/apply', { agent: 'codex', action: 'install', target: 'probe@codex353', marketplace: 'https://github.com/ap353-fixture/codex-market', marketplaceName: 'codex353', confirmed: true });
    assert.equal(reinstall.status, 'failed'); assert.equal(reinstall.reason, 'native-plugin-already-installed');
    assert.equal((await turn('codex')).executions, 1, 'refused install changed existing plugin');
    console.log('PASS native source change invalidates trust, excluded dependency does not; stale approval and overwrite install rejected');
    for (const a of ['codex', 'omp']) {
      await apply(a, 'uninstall', `probe@${a}353`);
      const removed = await turn(a);
      assert.equal(removed.executions, 0);
      assert.doesNotMatch(JSON.stringify(removed.outputs), /PLUGIN_SKILL_ADOPTED|PLUGIN_MCP_CALLED/, `${a} uninstalled plugin Skill/MCP adopted`);
      assert.equal((await rpc('plugins/list', { agent: a })).hooks.length, 0);
    }
    console.log('PASS original role volumes restore accepted plugins without install/replay; uninstall removes new-session Hook/Skill/MCP adoption');
  }
}
try {
  await exerciseNativePlugins();
} finally {
  if (client) { for (const id of ids) await client.archiveAgent(id).catch(() => {}); await client.close(); }
  owner.kill('SIGTERM'); modelServer.close(); modelServer.closeAllConnections(); marketplaceServer?.close();
}
