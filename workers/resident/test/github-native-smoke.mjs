// Real Paseo -> Codex/OMP -> shell -> managed gh/Git. Only model responses and
// GitHub TLS are loopback fixtures; no paid inference or real GitHub credentials.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { spawn, execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { readFile, writeFile, mkdir, symlink, rename } from 'node:fs/promises';
import { setTimeout as delay } from 'node:timers/promises';
import { connectLocalPaseo } from '/opt/agent-runtime/dist/paseo/client.js';
import { loadOrCreateDaemonKeyPair } from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js';

const observations = new Map();
let sequence = 0;
const modelServer = createServer(async (req, res) => {
 if (req.method !== 'POST') { res.writeHead(404); res.end(); return; }
 let raw = ''; for await (const chunk of req) raw += chunk;
 const body = JSON.parse(raw);
 const codex = req.url.includes('/responses');
 const messages = codex ? body.input : body.messages;
 const prompt = JSON.stringify([...messages].reverse().find((message) => message.role === 'user') ?? '');
 const probe = prompt.match(/PROBE338:([a-z-]+)/)?.[1];
 const callId = `call338_${probe?.replaceAll('-', '_')}`;
 const output = messages.find((message) => codex ? message.type === 'function_call_output' && message.call_id === callId : message.role === 'tool' && message.tool_call_id === callId);
 if (output) observations.set(probe, JSON.stringify(output));
 const command = 'python3 /tmp/github-tests/github-native-probe.py';
 res.writeHead(200, { 'content-type': 'text/event-stream' });
 if (codex) {
  const id = `resp_${++sequence}`;
  const response = { id, object: 'response', created_at: 1, status: 'in_progress', model: body.model, output: [] };
  let seq = 0;
  const event = (type, data) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: seq++, ...data })}\n\n`);
  event('response.created', { response });
  let item;
  if (probe && !output) {
   const tool = body.tools.find((candidate) => candidate.name === 'exec_command' || candidate.name === 'shell_command');
   assert.ok(tool, 'native Codex shell tool unavailable');
   const args = JSON.stringify(tool.name === 'exec_command' ? { cmd: command, max_output_tokens: 200 } : { command });
   item = { id: `fc_${sequence}`, type: 'function_call', call_id: callId, name: tool.name, arguments: args, status: 'completed' };
   event('response.output_item.added', { output_index: 0, item: { ...item, status: 'in_progress', arguments: '' } });
   event('response.function_call_arguments.delta', { item_id: item.id, output_index: 0, delta: args });
   event('response.function_call_arguments.done', { item_id: item.id, output_index: 0, arguments: args });
  } else {
   item = { id: `msg_${sequence}`, type: 'message', role: 'assistant', status: 'completed', content: [{ type: 'output_text', text: 'probe complete', annotations: [] }] };
   event('response.output_item.added', { output_index: 0, item: { ...item, status: 'in_progress', content: [] } });
   event('response.content_part.added', { item_id: item.id, output_index: 0, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } });
   event('response.output_text.delta', { item_id: item.id, output_index: 0, content_index: 0, delta: 'probe complete' });
   event('response.output_text.done', { item_id: item.id, output_index: 0, content_index: 0, text: 'probe complete' });
   event('response.content_part.done', { item_id: item.id, output_index: 0, content_index: 0, part: item.content[0] });
  }
  event('response.output_item.done', { output_index: 0, item });
  event('response.completed', { response: { ...response, status: 'completed', output: [item], usage: { input_tokens: 10, output_tokens: 5, total_tokens: 15 } } });
  res.end();
 } else {
  const chunk = (delta, finish_reason = null) => res.write(`data: ${JSON.stringify({ id: 'github338', object: 'chat.completion.chunk', created: 1, model: body.model, choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
  chunk({ role: 'assistant' });
  if (probe && !output) {
   assert.ok(body.tools.some((candidate) => candidate.function?.name === 'bash'), 'native OMP bash tool unavailable');
   chunk({ tool_calls: [{ index: 0, id: callId, type: 'function', function: { name: 'bash', arguments: JSON.stringify({ command }) } }] }, 'tool_calls');
  } else chunk({ content: 'probe complete' }, 'stop');
  res.end('data: [DONE]\n\n');
 }
});
modelServer.listen(47123, '127.0.0.1'); await once(modelServer, 'listening');
const home = process.env.HOME;
await mkdir(`${home}/.codex`, { recursive: true }); await mkdir('/etc/omp-config', { recursive: true });
await mkdir(`${home}/.paseo`, { recursive: true });
await writeFile(`${home}/.codex/config.toml`, 'model = "github338"\nmodel_provider = "offline"\napproval_policy = "never"\nsandbox_mode = "workspace-write"\n[sandbox_workspace_write]\nnetwork_access = true\n[model_providers.offline]\nname = "Offline fixture"\nbase_url = "http://127.0.0.1:47123/codex"\nwire_api = "responses"\nrequires_openai_auth = false\n');
await writeFile(`${home}/.paseo/config.json`, JSON.stringify({ version: 1, daemon: { hostnames: ['localhost', '127.0.0.1'] }, agents: { providers: { omp: { enabled: true } } } }));
const model = { id: 'github338', name: 'GitHub fixture', reasoning: false, input: ['text'], contextWindow: 400000, maxTokens: 16384, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } };
await writeFile('/etc/omp-config/config.yml', JSON.stringify({ setupVersion: 2, enabledModels: ['offline/github338'], modelRoles: { default: 'offline/github338' } }));
await writeFile('/etc/omp-config/models.yml', JSON.stringify({ providers: { offline: { api: 'openai-completions', baseUrl: 'http://127.0.0.1:47123/omp', apiKey: 'offline-fixture', models: [model] } } }));
process.env.PASEO_HOME = `${home}/.paseo`; process.env.PASEO_PASSWORD = randomBytes(24).toString('hex'); process.env.IPC_TOKEN_FILE = `${home}/ipc-token`;
await loadOrCreateDaemonKeyPair(process.env.PASEO_HOME); await writeFile(process.env.IPC_TOKEN_FILE, randomBytes(24).toString('hex'));
const owner = spawn('/usr/local/bin/resident-start', [], { env: process.env, stdio: 'ignore' });
let client;
try {
 const startupDeadline = performance.now() + 60_000;
 for (;;) {
  try {
   client = await connectLocalPaseo();
   break;
  } catch (cause) {
   if (owner.exitCode !== null || owner.signalCode || performance.now() >= startupDeadline) {
    throw new Error('GitHub fixture Paseo did not become ready', { cause });
   }
   await delay(500);
  }
 }
 const daemonPid = execFileSync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'pid', 'paseo-daemon'], { encoding: 'utf8' }).trim();
 const agents = new Map();
 for (const provider of ['codex', 'omp']) {
  const cwd = `/workspace/github338-${provider}`; await mkdir(cwd);
  const agent = await client.createAgent({ provider, cwd, model: provider === 'codex' ? 'github338' : 'offline/github338', modeId: provider === 'codex' ? 'auto' : 'full' });
  agents.set(provider, agent.id);
 }
 for (const stage of ['before', 'after']) {
  if (stage === 'after') {
   const source = '/tmp/github-projection-source'; await mkdir(`${source}/native-rotated`);
   await writeFile(`${source}/native-rotated/token`, 'synthetic-338-native-rotated', { mode: 0o400 });
   await symlink('native-rotated', `${source}/..next`); await rename(`${source}/..next`, `${source}/..data`);
  }
  for (const [provider, id] of agents) {
   const probe = `${stage}-${provider}`;
   await client.sendMessage(id, `PROBE338:${probe}`); const result = await client.waitForFinish(id, 45_000);
   assert.equal(result.status, 'idle', `${provider} native turn failed`);
   assert.ok(observations.get(probe)?.includes(stage === 'before' ? 'github338-second' : 'github338-native-rotated'), `${provider} tool did not use current credential: ${observations.get(probe) ?? 'no tool output'}`);
  }
 }
 assert.equal(execFileSync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'pid', 'paseo-daemon'], { encoding: 'utf8' }).trim(), daemonPid, 'rotation restarted shared Paseo');
 console.log('PASS: real Paseo Codex auto/workspace-write and OMP shell tools execute fixed gh + native Git protocol, same native sessions adopt atomic credential replacement, shared daemon unchanged. Model and GitHub loopback fixtures only.');
} finally {
 await client?.close(); owner.kill('SIGTERM'); await Promise.race([once(owner, 'exit'), delay(25_000)]);
 modelServer.closeAllConnections(); modelServer.close();
}
