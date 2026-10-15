/**
 * IPC 边界测试（#87 验收）：hello 五路径（TS 侧）、单活跃驱逐、认证失败
 * 不扰动在途 active、增量帧超限、hello deadline、token 文件重读、stdio 免鉴权。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import net from 'node:net';
import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { PassThrough } from 'node:stream';
import { IpcServer, MAX_FRAME_BYTES, PROTOCOL_VERSION } from './index.js';

type Frame = Record<string, unknown>;

/** 测试用 NDJSON 客户端（按连接一实例）。 */
class TestClient {
  private lines: string[] = [];
  private waiters: ((line: string) => void)[] = [];
  private buf = '';
  readonly closed: Promise<void>;

  constructor(readonly sock: net.Socket) {
    this.closed = new Promise((resolve) => sock.once('close', resolve));
    sock.on('data', (chunk: Buffer) => {
      this.buf += chunk.toString('utf8');
      let nl = this.buf.indexOf('\n');
      while (nl >= 0) {
        const line = this.buf.slice(0, nl);
        this.buf = this.buf.slice(nl + 1);
        const waiter = this.waiters.shift();
        if (waiter) waiter(line);
        else this.lines.push(line);
        nl = this.buf.indexOf('\n');
      }
    });
  }

  send(frame: Frame): void {
    this.sock.write(JSON.stringify(frame) + '\n');
  }

  helloOk(id: number, token?: string): Promise<Frame> {
    this.send({ id, method: 'hello', params: { protocolVersion: PROTOCOL_VERSION, ...(token ? { token } : {}) } });
    return this.next();
  }

  next(timeoutMs = 2000): Promise<Frame> {
    const line = this.lines.shift();
    if (line !== undefined) return Promise.resolve(JSON.parse(line) as Frame);
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('next() 超时')), timeoutMs);
      this.waiters.push((l) => {
        clearTimeout(timer);
        resolve(JSON.parse(l) as Frame);
      });
    });
  }

  /** 已收到但未消费的行数（断言「无响应」用）。 */
  get pending(): number {
    return this.lines.length;
  }
}

function errCode(frame: Frame): number | undefined {
  const err = frame.error as { code?: number } | undefined;
  return err?.code;
}

/** hello 响应帧里的 result.ok（帧形如 {id, result:{ok,...}}）。 */
function helloOk(frame: Frame): boolean | undefined {
  const result = frame.result as { ok?: boolean } | undefined;
  return result?.ok;
}

async function startServer(opts: { helloDeadlineMs?: number; token?: string } = {}): Promise<{ server: IpcServer; port: number }> {
  const server = new IpcServer('test');
  server.requireAuth = true;
  const token = opts.token ?? 'secret-token';
  server.tokenProvider = () => Buffer.from(token);
  if (opts.helloDeadlineMs !== undefined) server.helloDeadlineMs = opts.helloDeadlineMs;
  server.on('ping', async () => ({ pong: true, version: 'test' }));
  const port = await server.listen(0, '127.0.0.1');
  return { server, port };
}

function connect(port: number): Promise<TestClient> {
  return new Promise((resolve, reject) => {
    const sock = net.connect(port, '127.0.0.1');
    sock.once('connect', () => resolve(new TestClient(sock)));
    sock.once('error', reject);
  });
}

test('hello 成功：认证通过、响应实例信息、连接可用', async () => {
  const { server, port } = await startServer();
  const c = await connect(port);
  const res = (await c.helloOk(1, 'secret-token')).result as {
    ok?: boolean; protocolVersion?: number; runtimeInstanceId?: string; runtimeVersion?: string;
  };
  assert.equal(res.ok, true);
  assert.equal(res.protocolVersion, PROTOCOL_VERSION);
  assert.equal(typeof res.runtimeInstanceId, 'string');
  assert.equal(res.runtimeVersion, 'test');
  c.send({ id: 2, method: 'ping', params: {} });
  const pong = await c.next();
  assert.equal((pong.result as { pong?: boolean }).pong, true);
  await server.close();
});

test('hello 认证失败：-32001 且连接被关闭', async () => {
  const { server, port } = await startServer();
  const c = await connect(port);
  const res = await c.helloOk(1, 'wrong-token');
  assert.equal(errCode(res), -32001);
  await c.closed;
  await server.close();
});

for (const version of [1, 3, '2', null, undefined]) {
  test(`hello strict version mismatch (${String(version)}): -32002 and closed`, async (t) => {
    assert.equal(PROTOCOL_VERSION, 2);
    const { server, port } = await startServer();
    t.after(() => server.close());
    const c = await connect(port);
    c.send({ id: 1, method: 'hello', params: { protocolVersion: version, token: 'secret-token' } });
    assert.equal(errCode(await c.next()), -32002);
    await c.closed;
    assert.equal(server.authenticatedConnections, 0);
  });
}

test('未认证先发他法：连接被关闭且无任何响应', async () => {
  const { server, port } = await startServer();
  const c = await connect(port);
  c.send({ id: 1, method: 'ping', params: {} });
  await c.closed;
  await new Promise((resolve) => setTimeout(resolve, 50)); // 留窗口确认无迟到响应
  assert.equal(c.pending, 0);
  await server.close();
});

test('hello deadline：未认证连接超时被关闭', async () => {
  const { server, port } = await startServer({ helloDeadlineMs: 150 });
  const c = await connect(port);
  await c.closed;
  await server.close();
});

test('单活跃驱逐：新认证成功关闭旧 active，事件只达新连接', async () => {
  const { server, port } = await startServer();
  const c1 = await connect(port);
  assert.equal(helloOk((await c1.helloOk(1, 'secret-token'))), true);
  const c2 = await connect(port);
  assert.equal(helloOk((await c2.helloOk(1, 'secret-token'))), true);
  await c1.closed; // 旧 active 被驱逐
  server.emit('runtime.ready', { version: 'test' });
  const evt = await c2.next();
  assert.equal(evt.method, 'runtime.ready');
  assert.equal(c1.pending, 0); // 旧连接不再收到事件
  await server.close();
});

test('认证失败不扰动在途 active', async () => {
  const { server, port } = await startServer();
  const c1 = await connect(port);
  assert.equal(helloOk(await c1.helloOk(1, 'secret-token')), true);
  const c2 = await connect(port);
  const errRes = await c2.helloOk(1, 'wrong-token');
  assert.equal(errCode(errRes), -32001);
  await c2.closed;
  // c1 不受影响：请求与事件照常
  c1.send({ id: 2, method: 'ping', params: {} });
  const pong = await c1.next();
  assert.equal((pong.result as { pong?: boolean }).pong, true);
  server.emit('runtime.ready', { version: 'test' });
  const evt = await c1.next();
  assert.equal(evt.method, 'runtime.ready');
  await server.close();
});

test('增量帧超限：>1MB 无换行即断（不等整行组装）', async () => {
  const { server, port } = await startServer();
  const c = await connect(port);
  assert.equal(helloOk(await c.helloOk(1, 'secret-token')), true);
  c.sock.write(Buffer.alloc(MAX_FRAME_BYTES + 1024, 0x61)); // 无换行
  await c.closed;
  await server.close();
});

test('token 投影文件每次 hello 重读（轮换收敛语义）', async () => {
  const dir = mkdtempSync(join(tmpdir(), 'ipc-token-'));
  const file = join(dir, 'token');
  writeFileSync(file, 'token-a');
  const server = new IpcServer('test');
  server.requireAuth = true;
  server.tokenProvider = () => {
    try {
      return readFileSync(file);
    } catch {
      return null;
    }
  };
  const port = await server.listen(0, '127.0.0.1');
  server.on('ping', async () => ({ pong: true, version: 'test' }));

  const c1 = await connect(port);
  assert.equal(helloOk(await c1.helloOk(1, 'token-a')), true);

  // 轮换 = 文件内容变化（kubelet 目录投影的最终一致更新）
  writeFileSync(file, 'token-b');

  // 旧 token 对新握手失效；且认证失败不驱逐在位 active
  const c2 = await connect(port);
  assert.equal(errCode(await c2.helloOk(1, 'token-a')), -32001);
  await c2.closed;
  c1.send({ id: 2, method: 'ping', params: {} });
  const pong = await c1.next();
  assert.equal((pong.result as { pong?: boolean }).pong, true);

  // 新 token 握手成功 → 驱逐 c1（旧凭据此刻起完全失效）
  const c3 = await connect(port);
  assert.equal(helloOk(await c3.helloOk(1, 'token-b')), true);
  await c1.closed;
  await server.close();
});

test('stdio 形态：免鉴权、attach 即 active、hello 无 token 通过', async () => {
  const server = new IpcServer('test');
  server.on('ping', async () => ({ pong: true, version: 'test' }));
  const input = new PassThrough();
  const output = new PassThrough();
  server.attach(input, output, () => input.destroy());

  // attach 即 active：启动事件可达（runtime.ready 语义）
  server.emit('runtime.ready', { version: 'test' });
  const ready = JSON.parse(await readLine(output)) as { method?: string };
  assert.equal(ready.method, 'runtime.ready');

  // hello 无 token 通过（同进程树信任）
  input.write(JSON.stringify({ id: 1, method: 'hello', params: { protocolVersion: PROTOCOL_VERSION } }) + '\n');
  const hello = JSON.parse(await readLine(output)) as { result?: { ok?: boolean } };
  assert.equal(hello.result?.ok, true);

  input.write(JSON.stringify({ id: 2, method: 'ping', params: {} }) + '\n');
  const pong = JSON.parse(await readLine(output)) as { result?: { pong?: boolean } };
  assert.equal(pong.result?.pong, true);
});

test('增量帧超限（带换行、同批到达）：完整超限帧同样被拒绝', async () => {
  const { server, port } = await startServer();
  const c = await connect(port);
  // 单次 write：合法 ping JSON 但总长 >1MB，换行符同批到达（review F1 复现路径）
  const pad = 'b'.repeat(MAX_FRAME_BYTES);
  c.sock.write(`{"id":1,"method":"ping","params":{"pad":"${pad}"}}
`);
  await c.closed;
  await new Promise((resolve) => setTimeout(resolve, 50)); // 留窗口确认无迟到响应
  assert.equal(c.pending, 0); // 超限 ping 不得被处理/响应
  await server.close();
});

test('空 token / 空 token 文件一律拒绝（fail-closed，review F2）', async () => {
  // 空 token 文件（空 Secret key 误配置形态）：一切握手拒绝
  const empty = new IpcServer('test');
  empty.requireAuth = true;
  empty.tokenProvider = () => Buffer.alloc(0);
  const emptyPort = await empty.listen(0, '127.0.0.1');
  const c1 = await connect(emptyPort);
  assert.equal(errCode(await c1.helloOk(1, 'any-token')), -32001);
  await c1.closed;
  const c2 = await connect(emptyPort);
  c2.send({ id: 1, method: 'hello', params: { protocolVersion: PROTOCOL_VERSION, token: '' } });
  assert.equal(errCode(await c2.next()), -32001);
  await c2.closed;
  await empty.close();

  // 非空 token 文件 + 空 token 请求：拒绝
  const { server, port } = await startServer();
  const c3 = await connect(port);
  c3.send({ id: 1, method: 'hello', params: { protocolVersion: PROTOCOL_VERSION, token: '' } });
  assert.equal(errCode(await c3.next()), -32001);
  await c3.closed;
  await server.close();
});

test('握手拒绝的错误帧先于断开送达（对端暂停读取时仍不丢，review S1）', async () => {
  const { server, port } = await startServer();
  const c = await connect(port);
  c.sock.pause(); // 对端暂不读：错误帧进入写路径
  c.send({ id: 1, method: 'hello', params: { protocolVersion: PROTOCOL_VERSION, token: 'wrong' } });
  await new Promise((resolve) => setTimeout(resolve, 150));
  c.sock.resume();
  const res = await c.next();
  assert.equal(errCode(res), -32001); // 错误码先到，断开在后
  await c.closed;
  await server.close();
});

function readLine(stream: PassThrough, timeoutMs = 2000): Promise<string> {
  return new Promise((resolve, reject) => {
    let buf = '';
    const timer = setTimeout(() => reject(new Error('readLine 超时')), timeoutMs);
    const onData = (chunk: Buffer): void => {
      buf += chunk.toString('utf8');
      const nl = buf.indexOf('\n');
      if (nl >= 0) {
        clearTimeout(timer);
        stream.off('data', onData);
        resolve(buf.slice(0, nl));
      }
    };
    stream.on('data', onData);
  });
}
