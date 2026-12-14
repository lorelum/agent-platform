// Targeted #334 final-image smoke. Real daemon/native IO; loopback protocol fixture,
// not real LLM inference. Invoked with the optional Linux HTTP test binary.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { spawn, execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { readFile, writeFile, mkdir, readdir } from 'node:fs/promises';
import { setTimeout as delay } from 'node:timers/promises';
import { connectLocalPaseo } from '/opt/agent-runtime/dist/paseo/client.js';
import { loadOrCreateDaemonKeyPair } from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js';

if (process.argv.includes('--restore')) {
 assert.equal(await readFile('/var/lib/worker-content/skills/demo/references/helper.txt', 'utf8'), 'skills334-pod-local\n');
 assert.equal(await readFile('/var/lib/worker-content/skills/unrelated/keep', 'utf8'), 'unrelated');
 await mkdir('/etc/omp-config', { recursive: true });
 await writeFile('/etc/omp-config/config.yml', '{}');
 await writeFile('/etc/omp-config/models.yml', '{}');
 // Run the actual entrypoint, replacing only its process owner to inspect initialization.
 await mkdir('/tmp/skills-init-bin', { recursive: true });
 await writeFile('/tmp/skills-init-bin/supervisord', '#!/bin/sh\nexit 0\n', { mode: 0o755 });
 execFileSync('/usr/local/bin/resident-start', { env: { ...process.env, PATH: `/tmp/skills-init-bin:${process.env.PATH}` } });
 assert.equal(await readFile('/root/.agents/skills/demo/references/helper.txt', 'utf8'), 'skills334-pod-local\n');
 console.log('PASS: new container + original shared volume + actual startup preserve Pod modifications; no template replay.');
 process.exit(0);
}
const requests = [];
const toolReads = [];
function textResponse(res, request, text) {
 const id = `resp_${requests.length}`, messageId = `msg_${requests.length}`;
 const item = { id: messageId, type: 'message', role: 'assistant', status: 'completed', content: [{ type: 'output_text', text, annotations: [] }] };
 const response = { id, object: 'response', created_at: 1, status: 'in_progress', model: request.model, output: [] };
 res.writeHead(200, { 'content-type': 'text/event-stream' }); let seq = 0;
 const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: seq++, ...data })}\n\n`);
 event('response.created', { response });
 event('response.output_item.added', { output_index: 0, item: { ...item, status: 'in_progress', content: [] } });
 event('response.content_part.added', { item_id: messageId, output_index: 0, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } });
 event('response.output_text.delta', { item_id: messageId, output_index: 0, content_index: 0, delta: text });
 event('response.output_text.done', { item_id: messageId, output_index: 0, content_index: 0, text });
 event('response.content_part.done', { item_id: messageId, output_index: 0, content_index: 0, part: item.content[0] });
 event('response.output_item.done', { output_index: 0, item });
 event('response.completed', { response: { ...response, status: 'completed', output: [item], usage: { input_tokens: 10, output_tokens: 5, total_tokens: 15 } } }); res.end();
}
const modelServer = createServer(async (req, res) => {
 if (req.method !== 'POST') { res.writeHead(404); res.end(); return; }
 let raw = ''; for await (const chunk of req) raw += chunk;
 const body = JSON.parse(raw); requests.push(body);
 const codex = req.url.includes('/responses');
 const messages = codex ? body.input : body.messages;
 const lastUser = [...messages].reverse().find((message) => message.role === 'user');
 const prompt = JSON.stringify(lastUser ?? '');
 const read = prompt.match(/READ334:([a-z-]+)/)?.[1];
 const callId = read ? `call334_${read.replaceAll('-', '_')}` : '';
 const output = messages.find((message) => (codex ? message.type === 'function_call_output' && message.call_id === callId : message.role === 'tool' && message.tool_call_id === callId));
 if (output) toolReads.push({ read, content: JSON.stringify(output) });
 if (codex) {
  if (read && !output) {
   const tool = body.tools.find((candidate) => candidate.name === 'exec_command' || candidate.name === 'shell_command');
   assert.ok(tool, `Codex shell tool unavailable: ${body.tools.map((tool) => tool.name).join(',')}`);
   const argumentsValue = JSON.stringify(tool.name === 'exec_command' ? { cmd: 'cat /root/.agents/skills/demo/references/helper.txt', max_output_tokens: 200 } : { command: 'cat /root/.agents/skills/demo/references/helper.txt' });
   const item = { id: `fc_${requests.length}`, type: 'function_call', call_id: callId, name: tool.name, arguments: argumentsValue, status: 'completed' };
   const response = { id: `resp_${requests.length}`, object: 'response', created_at: 1, status: 'in_progress', model: body.model, output: [] };
   res.writeHead(200, { 'content-type': 'text/event-stream' }); let sequence = 0;
   const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: sequence++, ...data })}\n\n`);
   event('response.created', { response }); event('response.output_item.added', { output_index: 0, item: { ...item, status: 'in_progress', arguments: '' } });
   event('response.function_call_arguments.delta', { item_id: item.id, output_index: 0, delta: argumentsValue });
   event('response.function_call_arguments.done', { item_id: item.id, output_index: 0, arguments: argumentsValue });
   event('response.output_item.done', { output_index: 0, item });
   event('response.completed', { response: { ...response, status: 'completed', output: [item], usage: { input_tokens: 10, output_tokens: 5, total_tokens: 15 } } }); res.end();
  } else textResponse(res, body, 'skills334-context retained.');
 } else {
  res.writeHead(200, { 'content-type': 'text/event-stream' });
  const chunk = (delta, finish_reason = null) => res.write(`data: ${JSON.stringify({ id: 'skills334', object: 'chat.completion.chunk', created: 1, model: body.model, choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
  chunk({ role: 'assistant' });
  if (read && !output) {
   const tool = body.tools.find((candidate) => candidate.function?.name === 'read'); assert.ok(tool, 'OMP read tool missing');
   chunk({ tool_calls: [{ index: 0, id: callId, type: 'function', function: { name: 'read', arguments: JSON.stringify({ path: '/root/.agents/skills/demo/references/helper.txt' }) } }] }, 'tool_calls');
  } else chunk({ content: 'skills334-context retained.' }, 'stop');
  res.end('data: [DONE]\n\n');
 }
});
modelServer.listen(47123, '127.0.0.1'); await once(modelServer, 'listening');
await mkdir('/etc/codex-config', { recursive: true }); await mkdir('/etc/omp-config', { recursive: true }); await mkdir('/root/.paseo', { recursive: true });
await writeFile('/etc/codex-config/config.toml', 'model = "skills334"\nmodel_provider = "offline"\napproval_policy = "never"\nsandbox_mode = "danger-full-access"\n[model_providers.offline]\nname = "Offline fixture"\nbase_url = "http://127.0.0.1:47123/codex"\nwire_api = "responses"\nrequires_openai_auth = false\n');
await writeFile('/root/.paseo/config.json', JSON.stringify({ version: 1, daemon: { hostnames: ['localhost', '127.0.0.1'] }, agents: { providers: { omp: { enabled: true } } } }));
const model = { id: 'skills334', name: 'Skills fixture', reasoning: false, input: ['text'], contextWindow: 400000, maxTokens: 16384, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } };
await writeFile('/etc/omp-config/config.yml', JSON.stringify({ setupVersion: 2, extendedContext: true, enabledModels: ['offline/skills334'], modelRoles: { default: 'offline/skills334' } }));
await writeFile('/etc/omp-config/models.yml', JSON.stringify({ providers: { offline: { api: 'openai-completions', baseUrl: 'http://127.0.0.1:47123/omp', apiKey: 'offline-fixture', models: [model] } } }));
await loadOrCreateDaemonKeyPair('/root/.paseo');
process.env.HOME = '/root'; process.env.PASEO_HOME = '/root/.paseo'; process.env.PASEO_PASSWORD = randomBytes(24).toString('hex'); process.env.IPC_TOKEN_FILE = '/tmp/skills-ipc-token';
await writeFile(process.env.IPC_TOKEN_FILE, randomBytes(24).toString('hex'), { mode: 0o600 });
const owner = spawn('/usr/local/bin/resident-start', [], { env: process.env, stdio: ['ignore', 'ignore', 'ignore'] });
let client;
const ids = [];
async function nativePids() {
 const result = new Set();
 for (const pid of await readdir('/proc')) {
  if (!/^\d+$/.test(pid)) continue;
  try { const argv = (await readFile(`/proc/${pid}/cmdline`, 'utf8')).split('\0'); if (argv[0].endsWith('/codex') && argv.includes('app-server')) result.add(Number(pid)); } catch { /* exited */ }
 }
 return result;
}
async function turn(id, prompt) {
 await client.sendMessage(id, prompt); const result = await client.waitForFinish(id, 45_000); assert.equal(result.status, 'idle', `native turn failed: ${result.status}`);
}
async function httpPhase(phase) {
 const child = spawn('/tmp/skills-http.test', ['-test.run=^TestSkillsNativeHTTPChain$', '-test.v', '-test.timeout=300s'], { env: { ...process.env, AP_SKILLS_NATIVE_PHASE: phase }, stdio: ['ignore', 'pipe', 'pipe'] });
 let output = ''; child.stdout.on('data', (data) => { output += data; }); child.stderr.on('data', (data) => { output += data; });
 const [code] = await once(child, 'exit'); assert.equal(code, 0, output); console.log(output.trim());
}
try {
 for (let attempt = 0; attempt < 90; attempt++) { try { client = await connectLocalPaseo(); break; } catch { await delay(500); } }
 assert.ok(client, 'local daemon did not start');
 const daemonPid = execFileSync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'pid', 'paseo-daemon'], { encoding: 'utf8' }).trim();
 const scopes = {};
 for (const provider of ['codex', 'omp']) {
  const create = async (name, extra = {}) => { const cwd = `/workspace/${provider}-${name}`; await mkdir(cwd, { recursive: true }); const agent = await client.createAgent({ provider, cwd, model: provider === 'codex' ? 'skills334' : 'offline/skills334', modeId: provider === 'codex' ? 'full-access' : 'full', ...extra }); ids.push(agent.id); return agent; };
  const normal = await create('normal'); await turn(normal.id, 'Remember skills334-context.');
  const blank = await create('blank'); const child = await create('child', { labels: { 'paseo.parent-agent-id': normal.id } });
  const archived = await create('archived'); await client.archiveAgent(archived.id);
  const background = await create('background', { background: true });
  scopes[provider] = { normal: normal.id, blank: blank.id, excluded: [child.id, archived.id, background.id], model: normal.model };
 }
 await writeFile('/tmp/skills-native-sessions.json', JSON.stringify(scopes));
 await mkdir('/var/lib/worker-content/skills/unrelated'); await writeFile('/var/lib/worker-content/skills/unrelated/keep', 'unrelated');
 const beforePids = await nativePids();
 await httpPhase('install'); assert.deepEqual(await nativePids(), beforePids, 'only-inject restarted a Codex process');
 for (const provider of ['codex', 'omp']) { await turn(scopes[provider].normal, `READ334:before-${provider}`); assert.ok(toolReads.some((read) => read.read === `before-${provider}` && read.content.includes('skills334-helper-before')), `${provider} did not actually read helper before`); }
 // Force real daemon pagination ahead of older targets, with bounded live processes.
 for (let index = 0; index < 201; index += 4) {
  const oldPids = await nativePids();
  for (let offset = index; offset < Math.min(index + 4, 201); offset++) { const agent = await client.createAgent({ provider: 'codex', cwd: '/workspace', model: 'skills334', labels: { 'paseo.parent-agent-id': scopes.codex.normal } }); ids.push(agent.id); }
  for (const pid of await nativePids()) if (!oldPids.has(pid)) { try { process.kill(pid, 'SIGTERM'); } catch { /* exited */ } }
 }
 const firstPage = await client.fetchAgents({ includeBackground: false, filter: { includeArchived: false, includeBackground: false }, sort: [{ key: 'created_at', direction: 'desc' }], page: { limit: 200 } });
 assert.equal(firstPage.pageInfo.hasMore, true, 'real directory did not paginate');
 await httpPhase('reload');
 // The pinned standalone daemon only supports explicit user refresh.
 for (const { normal } of Object.values(scopes)) await client.refreshAgent(normal);
 for (const provider of ['codex', 'omp']) {
  const scope = scopes[provider]; const snapshot = (await client.fetchAgent({ agentId: scope.normal })).agent;
  assert.equal(snapshot.model, provider === 'codex' ? 'skills334' : 'offline/skills334');
  assert.equal(snapshot.currentModeId, provider === 'codex' ? 'full-access' : 'full');
  await turn(scope.normal, `READ334:after-${provider}`);
  assert.ok(toolReads.some((read) => read.read === `after-${provider}` && read.content.includes('skills334-helper-after')), `${provider} did not read updated helper: ${JSON.stringify({ recentReads: toolReads.slice(-4), lastInput: (requests.at(-1)?.input ?? requests.at(-1)?.messages)?.slice(-3) })}`);
  assert.ok(JSON.stringify(requests.at(-1)).includes('skills334-context'), `${provider} lost history`);
  const cwd = `/workspace/${provider}-new`; await mkdir(cwd);
  const fresh = await client.createAgent({ provider, cwd, model: snapshot.model, modeId: snapshot.currentModeId }); ids.push(fresh.id);
  await turn(fresh.id, `READ334:new-${provider}`); assert.ok(toolReads.some((read) => read.read === `new-${provider}` && read.content.includes('skills334-helper-after')));
 }
 assert.equal(execFileSync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'pid', 'paseo-daemon'], { encoding: 'utf8' }).trim(), daemonPid, 'shared daemon restarted');
 await writeFile('/var/lib/worker-content/skills/demo/references/helper.txt', 'skills334-pod-local\n');
 await httpPhase('platform-only'); assert.equal(await readFile('/root/.agents/skills/demo/references/helper.txt', 'utf8'), 'skills334-pod-local\n');
 console.log('PASS: actual HTTP/IPC, 200-entry pagination, scope exclusions, zero-turn failures, retained history/models, shared helper IO before/after/new sessions, stable daemon, no automatic template propagation. Offline fixture only.');
} finally {
 await client?.close(); owner.kill('SIGTERM');
 await Promise.race([once(owner, 'exit'), delay(25_000)]);
 modelServer.closeAllConnections(); modelServer.close();
}
