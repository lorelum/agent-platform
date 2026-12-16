import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { on, once } from 'node:events';
import { readFileSync, readlinkSync, existsSync } from 'node:fs';
import { request } from 'node:https';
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
  const deadline = performance.now() + 10_000;
  for (;;) {
    try { return await dial(4600); }
    catch (error) {
      if (error.code !== 'ECONNREFUSED' || performance.now() >= deadline) throw error;
      await sleep();
    }
  }
}

async function openBridgeWebSocket(url, protocols, options) {
  const deadline = performance.now() + 10_000;
  for (;;) {
    const socket = new WebSocket(url, protocols, options);
    try {
      await once(socket, 'open');
      return socket;
    } catch (error) {
      socket.terminate();
      if (error?.code !== 'ECONNREFUSED' || performance.now() >= deadline) throw error;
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
assert.equal(applied.result?.reloadStatus, 'partial');
assert.equal(readFileSync('/root/.codex/AGENTS.md', 'utf8'), content);
ipc.destroy();
await assert.rejects(dial(6767), { code: 'ECONNREFUSED' });
assert.equal(existsSync('/opt/worker-deps/node_modules/@getpaseo/server'), false);
console.log('authenticated IPC, verified file write and failed native connection; Paseo listener absent');

const denied = process.env.BRIDGE_TEST_DENIED === '1';
const ws = await openBridgeWebSocket('wss://127.0.0.1:4601/v1/process', 'ap-worker-bridge.v2', {
  cert: read('central.pem'), key: read('central.key'), ca: read('worker-ca.pem'),
});
const inbox = on(ws, 'message', { close: ['close'] });
let started = false;
let initialized = false;
let execSent = false;
let execDone = false;
let pendingCredit = 0;
let stdout = '';
let stderr = '';
let finished;
const decoder = new TextDecoder();
function sendNative(...messages) {
  assert.equal(pendingCredit, 0);
  const packet = Buffer.from(`\x01${messages.map((message) => JSON.stringify(message)).join('\n')}\n`);
  pendingCredit = packet.length - 1;
  ws.send(packet);
}
ws.send(JSON.stringify({ type: 'PREPARE_START', podUid: 'fixture-pod', launch: 'codex-app-server', writerKey: 'image-smoke' }));
for await (const [packet, binary] of inbox) {
  if (binary) {
    assert.ok(started);
    if (packet[0] === 3) {
      stderr += packet.subarray(1).toString();
      continue;
    }
    assert.equal(packet[0], 2);
    stdout += decoder.decode(packet.subarray(1), { stream: true });
    if (denied) continue;
    for (let end; (end = stdout.indexOf('\n')) !== -1; ) {
      const frame = JSON.parse(stdout.slice(0, end));
      stdout = stdout.slice(end + 1);
      if (frame.id === 1) {
        assert.ok(frame.result, JSON.stringify(frame));
        initialized = true;
      } else if (frame.id === 2) {
        assert.equal(frame.result?.exitCode, 0, JSON.stringify(frame));
        assert.equal(readFileSync('/workspace/probe-ready', 'utf8'), 'sandboxed\n');
        execDone = true;
        ws.send(JSON.stringify({ type: 'STDIN_EOF' }));
      }
    }
  } else {
    const frame = JSON.parse(packet);
    if (frame.type === 'START_PREPARED') {
      ws.send(JSON.stringify({ type: 'START', podUid: 'fixture-pod', cwd: '/workspace', launch: 'codex-app-server' }));
      continue;
    }
    if (!started) {
      assert.deepEqual(frame, { type: 'STARTED', bytes: 32768 });
      started = true;
      if (!denied) {
        sendNative({ id: 1, method: 'initialize', params: {
          clientInfo: { name: 'worker-bridge-smoke', version: '1' },
          capabilities: { experimentalApi: true },
        } });
      }
    } else if (frame.type === 'STDIN_CREDIT') {
      assert.ok(pendingCredit > 0);
      assert.equal(frame.bytes, pendingCredit);
      pendingCredit = 0;
    } else if (frame.type === 'FINISHED') {
      finished = frame;
    }
  }
  if (initialized && !execSent && pendingCredit === 0) {
    execSent = true;
    sendNative({ method: 'initialized' }, { id: 2, method: 'command/exec', params: {
      command: ['/bin/sh', '-ec',
        'if (: > /opt/bridge-outside) 2>/dev/null; then exit 42; fi; printf "sandboxed\\n" > probe-ready'],
      cwd: '/workspace',
      sandboxPolicy: { type: 'workspaceWrite', writableRoots: ['/workspace'], networkAccess: false,
        excludeTmpdirEnvVar: false, excludeSlashTmp: false },
    } });
  }
}
if (denied) {
  assert.equal(stdout, '');
  assert.match(stderr, /bwrap:.*(?:not permitted|permission|namespace)/i);
  assert.equal(finished?.reason, 'exit');
  assert.ok(finished?.exitCode > 0);
  assert.equal(existsSync('/workspace/native-spawned'), false);
  console.log('default Docker profile denied namespace setup before native exec');
} else {
  assert.ok(execDone, `Codex closed before sandbox command completed (${JSON.stringify(finished)})\n${stderr}`);
  assert.equal(finished?.reason, 'exit', JSON.stringify(finished));
  const namespace = readFileSync('/workspace/native-spawned', 'utf8').trim();
  assert.match(namespace, /^pid:\[\d+\]$/);
  assert.notEqual(namespace, readlinkSync('/proc/self/ns/pid'));
  assert.equal(existsSync('/opt/bridge-outside'), false);
  console.log('Codex launched in its own PID namespace; workspaceWrite allowed the workspace and denied /opt');
}

if (!denied) {
  const skillsRequest = (method, payload) => new Promise((resolve, reject) => {
    const body = payload && JSON.stringify({ podUid: 'fixture-pod', ...payload });
    const probe = request('https://127.0.0.1:4601/v1/skills?podUid=fixture-pod', {
      method, ca: read('worker-ca.pem'), cert: read('central.pem'), key: read('central.key'),
      ...(body ? { headers: { 'content-type': 'application/json' } } : {}),
    }, async response => {
      try {
        const chunks = [];
        for await (const chunk of response) chunks.push(chunk);
        resolve({ code: response.statusCode, headers: response.headers,
          payload: chunks.length && JSON.parse(Buffer.concat(chunks)) });
      } catch (error) {
        reject(error);
      }
    });
    probe.on('error', reject);
    probe.end(body);
  });
  const available = await skillsRequest('HEAD');
  assert.equal(available.code, 204);
  assert.equal(available.headers['x-ap-worker-pod-uid'], 'fixture-pod');
  assert.equal(available.headers['x-ap-worker-skills-version'], '1');

  const name = 'paseo-handoff';
  const selection = { mode: 'custom', skills: [name] };
  const applied = await skillsRequest('POST', {
    op: 'save', selection, previousSelection: { mode: 'custom', skills: [] }, confirmedRemovals: [],
  });
  assert.equal(applied.code, 200);
  assert.deepEqual(applied.payload.status.installed, [name]);
  assert.deepEqual(applied.payload.status.ops, []);
  const skillFile = `/root/.agents/skills/${name}/SKILL.md`;
  assert.deepEqual(readFileSync(skillFile), readFileSync(`/opt/paseo-worker-assets/skills/${name}/SKILL.md`));
  const removed = await skillsRequest('POST', { op: 'uninstall', selection });
  assert.equal(removed.code, 200);
  assert.equal(existsSync(skillFile), false);
  console.log('Worker Skills installed exact bundled bytes in native discovery and removed them');
}

if (!denied) {
  const terminalStatus = await new Promise((resolve, reject) => {
    const probe = request('https://127.0.0.1:4602/v1/terminal', {
      method: 'HEAD', ca: read('worker-ca.pem'), cert: read('central.pem'), key: read('central.key'),
      headers: { 'x-ap-worker-id': 'ctr-000000000001', 'x-ap-pod-uid': 'fixture-pod' },
    }, response => {
      response.resume();
      resolve([response.statusCode, response.headers['x-ap-terminal-launch']]);
    });
    probe.on('error', reject);
    probe.end();
  });
  assert.deepEqual(terminalStatus, [204, 'native-argv-v1'], 'the candidate advertises the verified Pod-bound native terminal launch capability');
  const omp = new WebSocket('wss://127.0.0.1:4601/v1/process', 'ap-worker-bridge.v2', {
    cert: read('central.pem'), key: read('central.key'), ca: read('worker-ca.pem'),
  });
  await once(omp, 'open');
  const events = on(omp, 'message', { close: ['close'] });
  const text = new TextDecoder();
  const eof = new Set();
  let ready = false, modelsChecked = false, terminal, remainder = '', errors = '';
  omp.send(JSON.stringify({ type: 'PREPARE_START', podUid: 'fixture-pod', launch: 'omp-rpc-ui', writerKey: 'image-smoke' }));
  for await (const [packet, binary] of events) {
    if (!binary) {
      const frame = JSON.parse(packet);
      if (frame.type === 'START_PREPARED') {
        omp.send(JSON.stringify({ type: 'START', podUid: 'fixture-pod', cwd: '/workspace',
          launch: 'omp-rpc-ui', omp: { noSession: true, noSkills: true, noTitle: true } }));
        continue;
      }
      if (frame.type === 'STDOUT_EOF' || frame.type === 'STDERR_EOF') eof.add(frame.type);
      if (frame.type === 'FINISHED') {
        assert.deepEqual(eof, new Set(['STDOUT_EOF', 'STDERR_EOF']));
        terminal = frame;
      } else {
        assert.ok(['STARTED', 'STDIN_CREDIT', 'STDOUT_EOF', 'STDERR_EOF'].includes(frame.type), JSON.stringify(frame));
      }
    } else if (packet[0] === 3) {
      errors += packet.subarray(1).toString();
    } else {
      assert.equal(packet[0], 2);
      remainder += text.decode(packet.subarray(1), { stream: true });
      for (let end; (end = remainder.indexOf('\n')) !== -1;) {
        const native = JSON.parse(remainder.slice(0, end));
        remainder = remainder.slice(end + 1);
        if (!ready && native.type === 'ready') {
          ready = true;
          omp.send(Buffer.from(`\x01${JSON.stringify({ id: 'smoke-models', type: 'get_available_models' })}\n`));
        } else if (ready && !modelsChecked && native.type === 'response' && native.id === 'smoke-models') {
          assert.equal(native.success, true, JSON.stringify(native));
          assert.ok(Array.isArray(native.data?.models), JSON.stringify(native));
          modelsChecked = true;
          omp.send(JSON.stringify({ type: 'TERMINATE' }));
        }
      }
    }
  }
  assert.ok(ready, `OMP did not report native readiness: ${errors}`);
  assert.ok(modelsChecked, `OMP did not answer get_available_models with noSkills/noTitle: ${errors}`);
  assert.equal(terminal?.reason, 'terminated', JSON.stringify(terminal));
  console.log('OMP launched with noSkills/noTitle, answered get_available_models, and stopped cleanly');
}
