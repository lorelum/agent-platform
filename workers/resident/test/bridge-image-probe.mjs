import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { once } from 'node:events';
import { readFileSync, readlinkSync, writeFileSync, existsSync } from 'node:fs';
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

const denied = process.env.BRIDGE_TEST_DENIED === '1';
const ws = new WebSocket('wss://127.0.0.1:4601/v1/process', 'ap-worker-bridge.v1', {
  cert: read('central.pem'), key: read('central.key'), ca: read('ca.pem'),
});
await once(ws, 'open');
let started = false;
let readySeen = false;
let stdout = '';
let stderr = '';
let finished;
ws.on('message', (packet, binary) => {
  if (binary) {
    assert.ok(started);
    if (packet[0] === 2) stdout += packet.subarray(1).toString();
    else if (packet[0] === 3) stderr += packet.subarray(1).toString();
    else assert.fail(`unexpected stream ${packet[0]}`);
    if (!denied && stdout.endsWith('\n')) {
      const [ready, namespace, init] = stdout.trim().split(' ');
      assert.equal(ready, 'ready');
      assert.equal(init, 'bwrap');
      assert.notEqual(namespace, readlinkSync('/proc/self/ns/pid'));
      readySeen = true;
      console.log('fixed Codex fixture ran inside its own PID namespace and launched nested bubblewrap');
      writeFileSync('/workspace/probe-ready', 'ready');
    }
    return;
  }
  const frame = JSON.parse(packet);
  if (!started) {
    assert.deepEqual(frame, { type: 'STARTED', bytes: 32768 });
    started = true;
  } else if (frame.type === 'FINISHED') finished = frame;
});
ws.send(JSON.stringify({ type: 'START', podUid: 'fixture-pod', cwd: '/workspace', launch: 'codex-app-server' }));
await once(ws, 'close');
if (denied) {
  assert.equal(stdout, '');
  assert.match(stderr, /bwrap:.*(?:not permitted|permission|namespace)/i);
  assert.equal(finished?.reason, 'exit');
  assert.ok(finished?.exitCode > 0);
  assert.equal(existsSync('/workspace/native-spawned'), false);
  console.log('default Docker profile denied namespace setup before native exec');
} else {
  assert.ok(readySeen, `sandbox fixture closed before readiness (result: ${JSON.stringify(finished)})\n${stderr}`);
}
