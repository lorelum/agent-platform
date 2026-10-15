/** agent/status diagnostics: authenticated IPC connections only. */

import test from 'node:test';
import assert from 'node:assert/strict';
import net from 'node:net';
import { PassThrough } from 'node:stream';
import { IpcServer, PROTOCOL_VERSION } from '../ipc/index.js';
import { registerStatusHandlers } from './status.js';

type Frame = Record<string, unknown>;

/** 响应 result 窄化（Frame 的 value 是 unknown）。 */
function resultOf(line: string): Record<string, unknown> {
  const frame: unknown = JSON.parse(line);
  assert.ok(frame !== null && typeof frame === 'object' && 'result' in frame);
  assert.ok(frame.result !== null && typeof frame.result === 'object', `帧缺 result: ${JSON.stringify(frame)}`);
  return { ...frame.result };
}

/** stdio 形态挂载（免鉴权）+ 状态方法注册。 */
function setup(): {
  server: IpcServer;
  send: (frame: Frame) => void;
  next: () => Promise<string>;
} {
  const server = new IpcServer('test');
  registerStatusHandlers(server);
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

test('status reports IPC connections only, without retired WS state or credentials', async () => {
  const { send, next } = setup();
  send({ id: 1, method: 'agent/status', params: {} });
  assert.deepEqual(resultOf(await next()), { connections: 1 });
});

test('tcp 形态：connections 随认证连接 0|1', async () => {
  // 直接在 tcp 服务器上验证 connections 字段（经真实 hello 路径）
  const server = new IpcServer('test');
  server.requireAuth = true;
  const token = 'secret-token';
  server.tokenProvider = () => Buffer.from(token);
  registerStatusHandlers(server);
  assert.equal(server.authenticatedConnections, 0);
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

  sock.write(JSON.stringify({ id: 1, method: 'hello', params: { protocolVersion: PROTOCOL_VERSION, token } }) + '\n');
  await readLine(); // hello-ok
  sock.write(JSON.stringify({ id: 2, method: 'agent/status', params: {} }) + '\n');
  const res = resultOf(await readLine());
  assert.deepEqual(res, { connections: 1 });

  sock.destroy();
  await server.close();
});
