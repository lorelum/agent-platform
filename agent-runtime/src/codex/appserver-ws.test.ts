/** WS health observation: no public session RPC/subscriptions. */
import test, { type TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { WebSocketServer, type WebSocket } from 'ws';
import { AppServerWsClient } from './appserver-ws.js';

type Frame = { id: number; method: string; params: unknown };
async function waitFor(condition: () => boolean): Promise<void> {
  const deadline = Date.now() + 5_000;
  while (!condition()) {
    assert.ok(Date.now() < deadline, 'timed out waiting for WS state');
    await new Promise((resolve) => setTimeout(resolve, 20));
  }
}
async function setup(t: TestContext, options: {
  token?: string;
  initialize?: (ws: WebSocket, frame: Frame) => void;
} = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'ws-observer-'));
  const tokenPath = join(dir, 'token');
  writeFileSync(tokenPath, options.token ?? 'ws-secret');
  const methods: string[][] = [];
  const params: unknown[] = [];
  const wss = new WebSocketServer({
    host: '127.0.0.1', port: 0,
    verifyClient: (info, cb) => cb(info.req.headers.authorization === 'Bearer ws-secret'),
  });
  wss.on('connection', (ws) => {
    const connectionMethods: string[] = [];
    methods.push(connectionMethods);
    ws.on('message', (data) => {
      const frame: Frame = JSON.parse(data.toString());
      connectionMethods.push(frame.method);
      params.push(frame.params);
      assert.equal(frame.method, 'initialize', 'observer must not issue thread/turn RPC');
      if (options.initialize) options.initialize(ws, frame);
      else ws.send(JSON.stringify({ id: frame.id, result: {} }));
    });
  });
  await new Promise<void>((resolve) => wss.once('listening', resolve));
  const address = wss.address();
  assert.ok(address !== null && typeof address !== 'string');
  const client = new AppServerWsClient(`ws://127.0.0.1:${address.port}`, tokenPath);
  t.after(async () => {
    client.stop();
    for (const ws of wss.clients) ws.terminate();
    await new Promise<void>((resolve) => wss.close(() => resolve()));
    rmSync(dir, { recursive: true, force: true });
  });
  return { client, wss, tokenPath, methods, params };
}

test('warmup authenticates and initializes once, exposes no session API', async (t) => {
  const { client, wss, methods, params } = await setup(t);
  assert.equal(client.connected, false);
  client.warmup();
  client.warmup();
  await waitFor(() => client.connected);
  assert.deepEqual(methods, [['initialize']]);
  assert.deepEqual(params, [{ clientInfo: { name: 'agent-runtime', version: '0.1.0' } }]);
  for (const name of ['call', 'startThread', 'startTurn', 'steer', 'interrupt', 'onNotification', 'onReconnected']) {
    assert.equal(name in client, false, `retired API: ${name}`);
  }
  for (const ws of wss.clients) {
    ws.send('invalid JSON');
    ws.send(JSON.stringify({ method: 'turn/started', params: {} }));
  }
  await new Promise((resolve) => setTimeout(resolve, 50));
  assert.deepEqual(methods, [['initialize']]);
  client.stop();
  assert.equal(client.connected, false);
});

test('wrong token fails closed; rotation is reread on retry', async (t) => {
  const { client, tokenPath, methods } = await setup(t, { token: 'wrong-token' });
  client.warmup();
  await new Promise((resolve) => setTimeout(resolve, 150));
  assert.equal(client.connected, false);
  assert.equal(methods.length, 0);
  writeFileSync(tokenPath, 'ws-secret');
  await waitFor(() => client.connected);
  assert.deepEqual(methods, [['initialize']]);
});

test('reconnect reinitializes without calls, rereads token; stop prevents reconnect', async (t) => {
  const { client, wss, tokenPath, methods } = await setup(t);
  client.warmup();
  await waitFor(() => client.connected);
  writeFileSync(tokenPath, 'wrong-token');
  for (const ws of wss.clients) ws.terminate();
  await waitFor(() => !client.connected);
  await new Promise((resolve) => setTimeout(resolve, 1_150));
  assert.equal(client.connected, false);
  assert.equal(methods.length, 1);
  writeFileSync(tokenPath, 'ws-secret');
  await waitFor(() => client.connected);
  assert.deepEqual(methods, [['initialize'], ['initialize']]);
  client.stop();
  client.warmup();
  await new Promise((resolve) => setTimeout(resolve, 1_150));
  assert.equal(client.connected, false);
  assert.equal(methods.length, 2);
});

test('initialize rejection is not connected; retry recovers', async (t) => {
  let reject = true;
  const { client, methods } = await setup(t, { initialize: (ws, frame) => {
    ws.send(JSON.stringify(reject
      ? { id: frame.id, error: { message: 'initialize rejected' } }
      : { id: frame.id, result: {} }));
  } });
  client.warmup();
  await waitFor(() => methods.length === 1);
  await new Promise((resolve) => setTimeout(resolve, 50));
  assert.equal(client.connected, false);
  reject = false;
  await waitFor(() => client.connected);
  assert.deepEqual(methods, [['initialize'], ['initialize']]);
});

test('wrong initialize response id is ignored; stop closes pending socket', async (t) => {
  const { client, wss, methods } = await setup(t, { initialize: (ws, frame) => {
    ws.send(JSON.stringify({ id: frame.id + 1, result: {} }));
  } });
  client.warmup();
  await waitFor(() => methods.length === 1);
  assert.equal(client.connected, false);
  client.stop();
  await waitFor(() => wss.clients.size === 0);
  assert.equal(client.connected, false);
});

test('socket closed during initialize retries without false connected state', async (t) => {
  let closeFirst = true;
  const { client, methods } = await setup(t, { initialize: (ws, frame) => {
    if (closeFirst) { closeFirst = false; ws.terminate(); }
    else ws.send(JSON.stringify({ id: frame.id, result: {} }));
  } });
  client.warmup();
  await waitFor(() => methods.length === 1);
  assert.equal(client.connected, false);
  await waitFor(() => client.connected);
  assert.deepEqual(methods, [['initialize'], ['initialize']]);
});
