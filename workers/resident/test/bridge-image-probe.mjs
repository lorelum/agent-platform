import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { once } from 'node:events';
import { readFileSync, writeFileSync, existsSync } from 'node:fs';
import { createRequire } from 'node:module';
import net from 'node:net';
import readline from 'node:readline';

const require = createRequire('/opt/agent-runtime/dist/index.js');
const WebSocket = require('ws');
const read = (name) => readFileSync(`/fixture/${name}`);
const sleep = () => new Promise((resolve) => setTimeout(resolve, 100));

async function dial(port) {
  const socket = net.createConnection(port, '127.0.0.1');
  await once(socket, 'connect');
  return socket;
}

async function waitForIPC() {
  for (let attempt = 0; ; attempt++) {
    try { return await dial(4600); }
    catch (error) {
      if (attempt === 29 || error.code !== 'ECONNREFUSED') throw error;
      await sleep();
    }
  }
}

async function rpc(socket, lines, id, method, params) {
  socket.write(`${JSON.stringify({ id, method, params })}\n`);
  const { value, done } = await lines.next();
  assert.equal(done, false, `IPC closed during ${method}`);
  const reply = JSON.parse(value);
  assert.equal(reply.id, id);
  return reply;
}

const bad = await waitForIPC();
const badLines = readline.createInterface({ input: bad })[Symbol.asyncIterator]();
const refused = await rpc(bad, badLines, 1, 'hello', { protocolVersion: 4, token: 'invalid-fixture-token' });
assert.equal(refused.error?.code, -32001);
bad.destroy();
const ipc = await dial(4600);
const lines = readline.createInterface({ input: ipc })[Symbol.asyncIterator]();
const hello = await rpc(ipc, lines, 1, 'hello', { protocolVersion: 4, token: read('ipc-token').toString() });
assert.equal(hello.result?.ok, true);
const pong = await rpc(ipc, lines, 2, 'ping');
assert.equal(pong.result?.pong, true);
const inspected = await rpc(ipc, lines, 3, 'instructions/inspect', { agent: 'codex' });
assert.equal(typeof inspected.result?.layout, 'string');
const content = '# Temporary instructions fixture\n';
const applied = await rpc(ipc, lines, 4, 'instructions/apply', {
  agent: 'codex', content, clear: false, reload: true, layout: inspected.result.layout,
  digest: createHash('sha256').update(content).digest('hex'),
});
assert.equal(applied.result?.file, 'succeeded');
assert.equal(applied.result?.reloadStatus, 'unknown');
assert.equal(readFileSync('/root/.codex/AGENTS.md', 'utf8'), content);
ipc.destroy();
await assert.rejects(dial(6767), { code: 'ECONNREFUSED' });
assert.equal(existsSync('/opt/worker-deps/node_modules/@getpaseo/server'), false);
console.log('authenticated IPC and write with unknown native reload; Paseo listener absent');

const ws = new WebSocket('wss://127.0.0.1:4601/v1/process', 'ap-worker-bridge.v1', {
  cert: read('central.pem'), key: read('central.key'), ca: read('ca.pem'),
});
await once(ws, 'open');
let started = false;
ws.on('message', (packet, binary) => {
  if (!binary) {
    assert.deepEqual(JSON.parse(packet), { type: 'STARTED', bytes: 32768 });
    started = true;
    return;
  }
  assert.ok(started);
  assert.equal(packet[0], 2);
  const pids = packet.subarray(1).toString().trim().split(' ');
  assert.equal(pids.length, 2);
  for (const pid of pids) assert.ok(existsSync(`/proc/${pid}`));
  console.log('fixed Codex fixture and descendant running before bridge SIGKILL');
  writeFileSync('/workspace/probe-ready', 'ready');
});
ws.send(JSON.stringify({ type: 'START', podUid: 'fixture-pod', cwd: '/workspace', launch: 'codex-app-server' }));
await once(ws, 'close');
