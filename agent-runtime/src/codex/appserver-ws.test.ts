/**
 * ws 客户端测试（#92）：Bearer 鉴权、call 往返、通知分发、断线清在途、
 * token 文件轮换收敛。fake app-server = ws 包服务端（升级层按 Bearer 校验，
 * 对齐 S0 S6：错 token → HTTP 401）。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { WebSocketServer } from 'ws';
import { AppServerWsClient } from './appserver-ws.js';

type Frame = { id?: number; method?: string; params?: unknown; result?: unknown; error?: { message: string } };
type OnCall = (f: Frame, reply: (result: unknown, error?: string) => void, notify: (method: string, params: unknown) => void) => void;

/** fake app-server：升级层校验 Authorization（错 token → 401）；行为回调。
 * 强制握手序（镜像真实 codex app-server）：每条连接 initialize 前收到其他
 * 方法一律拒以 "Not initialized"——客户端丢掉握手语义时全部用例变红。 */
function startFakeAppServer(onCall?: OnCall) {
  const wss = new WebSocketServer({
    host: '127.0.0.1',
    port: 0,
    verifyClient: (info, cb) => cb((info.req.headers.authorization ?? '') === 'Bearer ws-secret'),
  });
  wss.on('connection', (ws) => {
    let initialized = false; // 握手态按连接隔离（重连后需重新握手）
    ws.on('message', (data) => {
      const f = JSON.parse(data.toString('utf8')) as Frame;
      const reply = (result: unknown, error?: string) =>
        ws.send(JSON.stringify(error ? { id: f.id, error: { message: error } } : { id: f.id, result }));
      if (f.method !== 'initialize' && !initialized) {
        reply(null, 'Not initialized');
        return;
      }
      if (f.method === 'initialize') initialized = true;
      if (onCall) {
        onCall(f, reply, (method, params) => ws.send(JSON.stringify({ method, params })));
      } else {
        reply({}); // 无行为回调：默认应答（否则调用方永等）
      }
    });
  });
  const ready = new Promise<void>((resolve) => wss.once('listening', () => resolve()));
  return { wss, ready };
}

async function startClient(t: { after(fn: () => void): void }, token: string, onCall?: OnCall): Promise<{ client: AppServerWsClient; wss: WebSocketServer; tokenPath: string }> {
  const { wss, ready } = startFakeAppServer(onCall);
  await ready;
  const addr = wss.address();
  if (addr === null || typeof addr === 'string') throw new Error('wss 未监听');
  const tokenPath = join(mkdtempSync(join(tmpdir(), 'ws-tok-')), 'ws-token');
  writeFileSync(tokenPath, token);
  const client = new AppServerWsClient(`ws://127.0.0.1:${addr.port}`, tokenPath);
  t.after(() => {
    client.stop();
    for (const c of wss.clients) c.terminate();
    wss.close();
  });
  return { client, wss, tokenPath };
}

test('Bearer 鉴权 + call 往返 + 通知分发', async () => {
  const t = test;
  const { client } = await startClient(t, 'ws-secret', (f, reply, notify) => {
    if (f.method === 'thread/start') {
      reply({ thread: { id: 'th-1' } });
      notify('turn/started', { threadId: 'th-1', turn: { id: 'tu-1' } });
    } else {
      reply({});
    }
  });
  const events: unknown[] = [];
  client.onNotification('turn/started', (p) => events.push(p));
  const threadId = await client.startThread({ cwd: '/w' });
  assert.equal(threadId, 'th-1');
  assert.equal(client.connected, true);
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(events.length, 1);
});

test('错 token → 升级 401 → 退避不连通；stop 显式失败在途', async () => {
  const t = test;
  const { client } = await startClient(t, 'wrong-token');
  const pending = client.call('x', {});
  // 400ms 观察窗：不得连通（401 拒绝）、不得虚假失败/成功（退避等待中）
  const outcome = await Promise.race([
    pending.then(() => 'resolved', () => 'rejected'),
    new Promise<string>((r) => setTimeout(() => r('backing-off'), 400)),
  ]);
  assert.equal(outcome, 'backing-off');
  assert.equal(client.connected, false);
  client.stop();
  await assert.rejects(() => pending);
});

test('断线：在途请求显式失败、connected=false', async () => {
  const t = test;
  const { client, wss } = await startClient(t, 'ws-secret', (f, reply) => {
    if (f.method !== 'slow') reply({}); // slow 挂起不答（在途）
  });
  await client.call('warmup', {});
  const slow = client.call('slow', {});
  await new Promise((r) => setTimeout(r, 30));
  for (const c of wss.clients) c.terminate();
  await assert.rejects(() => slow);
  assert.equal(client.connected, false);
});

test('断连后自动重连：后续 call 成功（正向闭环）', async () => {
  const t = test;
  const { client, wss } = await startClient(t, 'ws-secret');
  await client.call('warmup', {});
  for (const c of wss.clients) c.terminate(); // 服务端断开（app-server 重启模拟）
  // 先观察到断开（close 事件传播），再等 onClose 退避（base 1s）后的自动重连
  let deadline = Date.now() + 2_000;
  while (Date.now() < deadline && client.connected) {
    await new Promise((r) => setTimeout(r, 50));
  }
  assert.equal(client.connected, false);
  deadline = Date.now() + 5_000;
  while (Date.now() < deadline && !client.connected) {
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.equal(client.connected, true);
  assert.deepEqual(await client.call('again', {}), {});
});

test('重连触发 onReconnected（首连不触发，#126 对账钩子）', async () => {
  const t = test;
  const { client, wss } = await startClient(t, 'ws-secret');
  let fired = 0;
  client.onReconnected(() => fired++);
  await client.call('warmup', {}); // 建立首连
  assert.equal(fired, 0); // 首连不触发（无断连窗口，无对账必要）
  for (const c of wss.clients) c.terminate(); // 模拟断连（app-server 崩溃/瞬断）
  let deadline = Date.now() + 2_000;
  while (Date.now() < deadline && client.connected) {
    await new Promise((r) => setTimeout(r, 50));
  }
  assert.equal(client.connected, false);
  assert.equal(fired, 0); // 断开本身不触发——重连成功才算
  deadline = Date.now() + 5_000;
  while (Date.now() < deadline && !client.connected) {
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.equal(client.connected, true);
  assert.equal(fired, 1); // 恰好一次
  // 再断再连：再次触发（每轮断连窗口都要对账）
  for (const c of wss.clients) c.terminate();
  deadline = Date.now() + 2_000;
  while (Date.now() < deadline && client.connected) {
    await new Promise((r) => setTimeout(r, 50));
  }
  assert.equal(client.connected, false);
  deadline = Date.now() + 5_000;
  while (Date.now() < deadline && !client.connected) {
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.equal(fired, 2);
});

test('逐连接握手：域方法必在 initialize 之后（方法顺序断言）', async () => {
  const t = test;
  const methods: string[] = [];
  const { client } = await startClient(t, 'ws-secret', (f, reply) => {
    methods.push(f.method ?? '');
    if (f.method === 'thread/start') reply({ thread: { id: 'th-i' } });
    else reply({});
  });
  assert.equal(await client.startThread({ cwd: '/w' }), 'th-i');
  assert.deepEqual(methods.slice(0, 2), ['initialize', 'thread/start']);
});

test('重连后重新握手：第二连接同样以 initialize 开头', async () => {
  const t = test;
  const perConn: string[][] = [];
  const { client, wss } = await startClient(t, 'ws-secret', (f, reply) => {
    (perConn[perConn.length - 1] ??= []).push(f.method ?? '');
    if (f.method === 'thread/start') reply({ thread: { id: 'th-r' } });
    else reply({});
  });
  wss.on('connection', () => perConn.push([])); // 连接事件先于任何消息，无竞态
  await client.call('warmup', {});
  for (const c of wss.clients) c.terminate();
  let deadline = Date.now() + 2_000;
  while (Date.now() < deadline && client.connected) {
    await new Promise((r) => setTimeout(r, 50));
  }
  assert.equal(client.connected, false);
  deadline = Date.now() + 5_000;
  while (Date.now() < deadline && !client.connected) {
    await new Promise((r) => setTimeout(r, 100));
  }
  assert.equal(client.connected, true);
  assert.equal(await client.startThread({ cwd: '/w' }), 'th-r');
  assert.deepEqual(perConn.map((m) => m[0]), ['initialize', 'initialize']);
});

test('initialize 被拒：不假成功，connected 保持 false（退避重试中）', async () => {
  const t = test;
  const { client } = await startClient(t, 'ws-secret', (f, reply) => {
    if (f.method === 'initialize') reply(null, 'handshake boom');
    else reply({});
  });
  const pending = client.call('x', {});
  // 400ms 观察窗：握手被拒不连通、不虚假 resolve/reject（退避等待中）
  const outcome = await Promise.race([
    pending.then(() => 'resolved', () => 'rejected'),
    new Promise<string>((r) => setTimeout(() => r('backing-off'), 400)),
  ]);
  assert.equal(outcome, 'backing-off');
  assert.equal(client.connected, false);
  client.stop();
  await assert.rejects(() => pending);
});

// #174 v2.12 live 假失败的根因回归：懒连接下空闲容器 connected 恒 false
// （无任何业务调用 → 从未拨号），reload-catalog 的生效判据空转烧完预算。
// warmup 修复：启动即建连；首连非重连，不触发 #126 对账钩子。
test('warmup 预热：懒连接不拨号（bug 形态存档）→ warmup 后 connected 翻真、首连不触发对账钩子', async () => {
  const t = test;
  const { client } = await startClient(t, 'ws-secret');
  let fired = 0;
  client.onReconnected(() => fired++);
  // bug 形态存档：服务端健康、客户端空闲 → 无连接（此前判据在此空转）
  await new Promise((r) => setTimeout(r, 150));
  assert.equal(client.connected, false);
  client.warmup();
  let deadline = Date.now() + 3_000;
  while (Date.now() < deadline && !client.connected) {
    await new Promise((r) => setTimeout(r, 50));
  }
  assert.equal(client.connected, true);
  assert.equal(fired, 0); // 首连不触发（hadConnection 语义）
  assert.deepEqual(await client.call('after-warmup', {}), {}); // 预热后业务调用直达
});
