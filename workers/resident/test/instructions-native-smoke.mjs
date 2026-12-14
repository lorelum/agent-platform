// #336 final native layout proof. Real HTTP/IPC/Paseo/native programs;
// loopback model protocol fixture only, not real LLM inference or a cluster.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { spawn, execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import { setTimeout as delay } from 'node:timers/promises';
import { connectLocalPaseo } from '/opt/agent-runtime/dist/paseo/client.js';
import { loadOrCreateDaemonKeyPair } from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js';

if (process.argv.includes('--restore')) {
 await mkdir('/etc/omp-config', { recursive: true }); await writeFile('/etc/omp-config/config.yml', '{}'); await writeFile('/etc/omp-config/models.yml', '{}');
 await mkdir('/tmp/instructions-init-bin'); await writeFile('/tmp/instructions-init-bin/supervisord', '#!/bin/sh\nexit 0\n', { mode: 0o755 });
 execFileSync('/usr/local/bin/resident-start', { env: { ...process.env, PATH: `/tmp/instructions-init-bin:${process.env.PATH}` } });
 for (const path of ['/root/.codex/AGENTS.md', '/root/.omp/agent/AGENTS.md']) assert.equal(await readFile(path, 'utf8'), 'instructions336-pod-local');
 console.log('PASS original Codex/OMP volumes + replacement container + real startup preserve local edits; no library replay'); process.exit(0);
}
const requests = [];
const modelServer = createServer(async (req, res) => {
 if (req.method !== 'POST') { res.writeHead(404); res.end(); return; }
 let raw = ''; for await (const chunk of req) raw += chunk;
 const body = JSON.parse(raw); const provider = req.url.includes('/codex') ? 'codex' : 'omp'; requests.push({ provider, body });
 res.writeHead(200, { 'content-type': 'text/event-stream' });
 if (provider === 'codex') {
  const id = `resp_${requests.length}`, messageId = `msg_${requests.length}`;
  const item = { id: messageId, type: 'message', role: 'assistant', status: 'completed', content: [{ type: 'output_text', text: 'instructions336-history', annotations: [] }] };
  const response = { id, object: 'response', created_at: 1, status: 'in_progress', model: body.model, output: [] }; let sequence = 0;
  const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: sequence++, ...data })}\n\n`);
  event('response.created', { response }); event('response.output_item.added', { output_index: 0, item: { ...item, status: 'in_progress', content: [] } });
  event('response.content_part.added', { item_id: messageId, output_index: 0, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } });
  event('response.output_text.delta', { item_id: messageId, output_index: 0, content_index: 0, delta: 'instructions336-history' });
  event('response.output_text.done', { item_id: messageId, output_index: 0, content_index: 0, text: 'instructions336-history' });
  event('response.content_part.done', { item_id: messageId, output_index: 0, content_index: 0, part: item.content[0] }); event('response.output_item.done', { output_index: 0, item });
  event('response.completed', { response: { ...response, status: 'completed', output: [item], usage: { input_tokens: 10, output_tokens: 5, total_tokens: 15 } } });
 } else {
  res.write(`data: ${JSON.stringify({ id: 'instructions336', object: 'chat.completion.chunk', created: 1, model: body.model, choices: [{ index: 0, delta: { role: 'assistant', content: 'instructions336-history' }, finish_reason: 'stop' }] })}\n\n`); res.write('data: [DONE]\n\n');
 }
 res.end();
});
modelServer.listen(47123, '127.0.0.1'); await once(modelServer, 'listening');
await mkdir('/etc/codex-config', { recursive: true }); await mkdir('/etc/omp-config', { recursive: true }); await mkdir('/root/.paseo', { recursive: true });
await writeFile('/etc/codex-config/config.toml', 'model = "instructions336"\nmodel_provider = "offline"\napproval_policy = "never"\nsandbox_mode = "danger-full-access"\n[model_providers.offline]\nname = "Offline fixture"\nbase_url = "http://127.0.0.1:47123/codex"\nwire_api = "responses"\nrequires_openai_auth = false\n[projects."/workspace"]\ntrust_level = "trusted"\n');
await writeFile('/root/.paseo/config.json', JSON.stringify({ version: 1, daemon: { hostnames: ['localhost', '127.0.0.1'] }, agents: { providers: { omp: { enabled: true } } } }));
const model = { id: 'instructions336', name: 'Instructions fixture', reasoning: false, input: ['text'], contextWindow: 400000, maxTokens: 16384, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } };
await writeFile('/etc/omp-config/config.yml', JSON.stringify({ setupVersion: 2, extendedContext: true, enabledModels: ['offline/instructions336'], modelRoles: { default: 'offline/instructions336' } }));
await writeFile('/etc/omp-config/models.yml', JSON.stringify({ providers: { offline: { api: 'openai-completions', baseUrl: 'http://127.0.0.1:47123/omp', auth: 'none', models: [model] } } }));
await writeFile('/workspace/AGENTS.md', 'instructions336-project-retained'); execFileSync('git', ['init', '-q', '/workspace']);
await loadOrCreateDaemonKeyPair('/root/.paseo');
process.env.HOME = '/root'; process.env.PASEO_HOME = '/root/.paseo'; process.env.PASEO_PASSWORD = randomBytes(24).toString('hex'); process.env.IPC_TOKEN_FILE = '/tmp/instructions-ipc-token';
await writeFile(process.env.IPC_TOKEN_FILE, randomBytes(24).toString('hex'), { mode: 0o600 });
const owner = spawn('/usr/local/bin/resident-start', [], { env: process.env, stdio: ['ignore', 'ignore', 'inherit'] }); let client;
async function phase(name) {
 const child = spawn('/tmp/instructions-http.test', ['-test.run=^TestInstructionsNativeHTTPChain$', '-test.v', '-test.timeout=300s'], { env: { ...process.env, AP_INSTRUCTIONS_NATIVE_PHASE: name }, stdio: ['ignore', 'pipe', 'pipe'] });
 let output = ''; child.stdout.on('data', (data) => { output += data; }); child.stderr.on('data', (data) => { output += data; }); const [code] = await once(child, 'exit'); assert.equal(code, 0, output); console.log(output.trim());
}
async function probe(agent, provider, marker) {
 await client.sendMessage(agent.id, 'Verify instructions336 context.'); const finished = await client.waitForFinish(agent.id, 45_000); assert.equal(finished.status, 'idle');
 const body = JSON.stringify(requests.findLast((r) => r.provider === provider).body);
 assert.ok(body.includes(marker), `${provider} native request did not load ${marker}`); assert.ok(body.includes('instructions336-project-retained'), `${provider} project context missing`);
 return body;
}
try {
 for (let attempt = 0; attempt < 90; attempt++) { try { client = await connectLocalPaseo(); break; } catch { await delay(500); } } assert.ok(client, 'local Paseo unavailable');
 const daemonPid = execFileSync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'pid', 'paseo-daemon'], { encoding: 'utf8' }).trim();
 await phase('install'); const scopes = {};
 for (const provider of ['codex', 'omp']) {
  const create = async (name, extra = {}) => { const cwd = `/workspace/${provider}-${name}`; await mkdir(cwd, { recursive: true }); return client.createAgent({ provider, cwd, model: provider === 'codex' ? 'instructions336' : 'offline/instructions336', modeId: provider === 'codex' ? 'full-access' : 'full', ...extra }); };
  const normal = await create('normal'); await probe(normal, provider, `instructions336-${provider}-install`);
  const blank = await create('blank'); const child = await create('child', { labels: { 'paseo.parent-agent-id': normal.id } }); const archived = await create('archived'); await client.archiveAgent(archived.id); const background = await create('background', { background: true });
  scopes[provider] = { normal: normal.id, blank: blank.id, excluded: [child.id, archived.id, background.id], model: normal.model, cwd: normal.cwd };
 }
 await writeFile('/tmp/instructions-native-sessions.json', JSON.stringify(scopes)); await phase('reload');
 // This standalone fixture uses Paseo 0.17.4. Exercise the explicit user
 // refresh separately from AP's protected refresh request.
 for (const { normal } of Object.values(scopes)) await client.refreshAgent(normal);
 for (const provider of ['codex', 'omp']) {
  const scope = scopes[provider]; const agent = (await client.fetchAgent({ agentId: scope.normal })).agent; assert.equal(agent.model, scope.model);
  const body = await probe(agent, provider, `instructions336-${provider}-reload`); assert.ok(body.includes('instructions336-history'), `${provider} history lost`);
  const cwd = `/workspace/${provider}-new`; await mkdir(cwd); const fresh = await client.createAgent({ provider, cwd, model: agent.model, modeId: agent.currentModeId }); await probe(fresh, provider, `instructions336-${provider}-reload`);
 }
 assert.equal(execFileSync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'pid', 'paseo-daemon'], { encoding: 'utf8' }).trim(), daemonPid);
 await writeFile('/root/.codex/AGENTS.override.md', 'instructions336-codex-override');
 const override = await client.createAgent({ provider: 'codex', cwd: '/workspace', model: 'instructions336', modeId: 'full-access' }); const body = await probe(override, 'codex', 'instructions336-codex-override'); assert.ok(!body.includes('instructions336-codex-reload'), 'override did not shadow AGENTS.md');
 for (const path of ['/root/.codex/AGENTS.md', '/root/.omp/agent/AGENTS.md']) await writeFile(path, 'instructions336-pod-local');
 await phase('platform-only'); for (const path of ['/root/.codex/AGENTS.md', '/root/.omp/agent/AGENTS.md']) assert.equal(await readFile(path, 'utf8'), 'instructions336-pod-local');
 console.log('PASS HTTP/authenticated IPC/native prompt evidence: both providers install/reload/new sessions + project context; targeted zero-turn failure/exclusions; retained model/history; unchanged daemon; Codex override retained; library-only save does not propagate. Offline fixture only.');
} finally { await client?.close(); owner.kill('SIGTERM'); await Promise.race([once(owner, 'exit'), delay(25_000)]); modelServer.closeAllConnections(); modelServer.close(); }
