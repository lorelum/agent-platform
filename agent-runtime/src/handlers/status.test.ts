/**
 * 状态方法测试（#88 验收）：session/status 三态矩阵（unknown ≠ 已知无）、
 * agent/status（activeTurnCount null=unknown / appServer 三态 / connections 0|1）、
 * 响应不含凭据。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import net from 'node:net';
import { PassThrough } from 'node:stream';
import { IpcServer } from '../ipc/index.js';
import { registerStatusHandlers, type StatusSession } from './status.js';

type Frame = Record<string, unknown>;

/** 响应 result 窄化（Frame 的 value 是 unknown）。 */
function resultOf(frame: Frame): Record<string, unknown> {
  assert.ok(frame.result !== null && typeof frame.result === 'object', `帧缺 result: ${JSON.stringify(frame)}`);
  return frame.result as Record<string, unknown>;
}

/** 会话 fake：直接构造三态所需的最小行为。 */
function fakeSession(active: boolean, turnId: string | null = null): StatusSession {
  return {
    currentTurn: () => (active ? { turnId } : null),
    hasActiveTurn: () => active,
  };
}

/** stdio 形态挂载（免鉴权）+ 状态方法注册。 */
function setup(deps: { appServer: { connected: boolean } | null; sessions: Map<string, StatusSession> }): {
  server: IpcServer;
  send: (frame: Frame) => void;
  next: () => Promise<string>;
} {
  const server = new IpcServer('test');
  registerStatusHandlers(server, deps);
  const input = new PassThrough();
  const output = new PassThrough();
  server.attach(input, output, () => undefined);
  const lines: string[] = [];
  const waiters: ((line: string) => void)[] = [];
  output.on('data', (chunk: Buffer) => {
    const text = chunk.toString('utf8');
    let nl = text.indexOf('\n');
    while (nl >= 0) {
      const line = text.slice(0, nl);
      const waiter = waiters.shift();
      if (waiter) waiter(line);
      else lines.push(line);
      nl = text.indexOf('\n', nl + 1);
    }
  });
  return {
    server,
    send: (frame) => input.write(JSON.stringify(frame) + '\n'),
    next: () => {
      const line = lines.shift();
      if (line !== undefined) return Promise.resolve(line);
      return new Promise((resolve) => waiters.push(resolve));
    },
  };
}

test('session/status：live + active turn', async () => {
  const sessions = new Map([['s1', fakeSession(true, 'turn-9')]]);
  const { send, next } = setup({ appServer: { connected: true }, sessions });
  send({ id: 1, method: 'session/status', params: { sessionId: 's1' } });
  const res = resultOf(JSON.parse(await next()) as Frame);
  assert.equal(res.state, 'live');
  assert.deepEqual(res.currentTurn, { turnId: 'turn-9' });
});

test('session/status：live + null = 已知无活跃 turn', async () => {
  const sessions = new Map([['s1', fakeSession(false)]]);
  const { send, next } = setup({ appServer: { connected: true }, sessions });
  send({ id: 1, method: 'session/status', params: { sessionId: 's1' } });
  const res = resultOf(JSON.parse(await next()) as Frame);
  assert.equal(res.state, 'live');
  assert.equal(res.currentTurn, null);
});

test('session/status 三态矩阵：unknown + null = 无法确认（≠ 已知无）', async () => {
  const sessions = new Map<string, StatusSession>(); // 空册：重启后丢失 / 从未存在
  const { send, next } = setup({ appServer: { connected: true }, sessions });
  send({ id: 1, method: 'session/status', params: { sessionId: 'gone' } });
  const gone = resultOf(JSON.parse(await next()) as Frame);
  assert.equal(gone.state, 'unknown');
  assert.equal(gone.currentTurn, null);

  send({ id: 2, method: 'session/status', params: {} }); // 无 sessionId：同样无法确认
  const noId = resultOf(JSON.parse(await next()) as Frame);
  assert.equal(noId.state, 'unknown');
  assert.equal(noId.currentTurn, null);
});

test('agent/status：appServer connected → activeTurnCount 数值', async () => {
  const sessions = new Map([
    ['s1', fakeSession(true, 't1')],
    ['s2', fakeSession(false)],
    ['s3', fakeSession(true, 't3')],
  ]);
  const { send, next } = setup({ appServer: { connected: true }, sessions });
  send({ id: 1, method: 'agent/status', params: {} });
  const res = resultOf(JSON.parse(await next()) as Frame);
  assert.equal(res.activeTurnCount, 2);
  assert.equal(res.appServer, 'connected');
  assert.equal(res.connections, 1); // stdio attach 即 active
});

test('agent/status：appServer disconnected → activeTurnCount null（unknown）', async () => {
  const sessions = new Map([['s1', fakeSession(true, 't1')]]);
  const { send, next } = setup({ appServer: { connected: false }, sessions });
  send({ id: 1, method: 'agent/status', params: {} });
  const res = resultOf(JSON.parse(await next()) as Frame);
  assert.equal(res.activeTurnCount, null); // 断连时本进程计数不可信
  assert.equal(res.appServer, 'disconnected');
});

test('agent/status：tcp 形态（appServer=null）→ unknown', async () => {
  const { send, next } = setup({ appServer: null, sessions: new Map() });
  send({ id: 1, method: 'agent/status', params: {} });
  const res = resultOf(JSON.parse(await next()) as Frame);
  assert.equal(res.activeTurnCount, null);
  assert.equal(res.appServer, 'unknown');
});

test('状态响应不含凭据（无 token 字段）', async () => {
  const { send, next } = setup({ appServer: { connected: true }, sessions: new Map() });
  send({ id: 1, method: 'agent/status', params: {} });
  send({ id: 2, method: 'session/status', params: { sessionId: 'x' } });
  for (const raw of [await next(), await next()]) {
    assert.ok(!/token|secret|credential/i.test(raw), `状态响应疑似含凭据: ${raw}`);
    const res = JSON.parse(raw) as Frame;
    const result = resultOf(res);
    assert.ok(!('token' in result));
  }
});

test('tcp 形态：connections 随认证连接 0|1', async () => {
  // 直接在 tcp 服务器上验证 connections 字段（经真实 hello 路径）
  const server = new IpcServer('test');
  server.requireAuth = true;
  const token = 'secret-token';
  server.tokenProvider = () => Buffer.from(token);
  registerStatusHandlers(server, { appServer: null, sessions: new Map() });
  const port = await server.listen(0, '127.0.0.1');

  const sock = net.connect(port, '127.0.0.1');
  await new Promise<void>((resolve) => sock.once('connect', resolve));
  const buf: string[] = [];
  sock.on('data', (c: Buffer) => buf.push(c.toString('utf8')));
  const readLine = () =>
    new Promise<string>((resolve) => {
      const poll = () => {
        const joined = buf.join('');
        const nl = joined.indexOf('\n');
        if (nl >= 0) {
          const line = joined.slice(0, nl);
          buf.length = 0;
          buf.push(joined.slice(nl + 1));
          resolve(line);
        } else setTimeout(poll, 10);
      };
      poll();
    });

  sock.write(JSON.stringify({ id: 1, method: 'hello', params: { protocolVersion: 1, token } }) + '\n');
  await readLine(); // hello-ok
  sock.write(JSON.stringify({ id: 2, method: 'agent/status', params: {} }) + '\n');
  const res = resultOf(JSON.parse(await readLine()) as Frame);
  assert.equal(res.connections, 1);
  assert.equal(res.appServer, 'unknown');

  sock.destroy();
  await server.close();
});
