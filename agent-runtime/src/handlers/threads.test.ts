/**
 * 会话列表测试（#114 验收）：分页白名单透传、最小投影字段、
 * path 等本地细节不透出、坏条目跳过、响应形态不符显式失败。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import { PassThrough } from 'node:stream';
import { IpcServer } from '../ipc/index.js';
import { registerThreadsHandlers } from './threads.js';

type Frame = Record<string, unknown>;

function resultOf(frame: Frame): Record<string, unknown> {
  assert.ok(frame.result !== null && typeof frame.result === 'object', `帧缺 result: ${JSON.stringify(frame)}`);
  return frame.result as Record<string, unknown>;
}

function errorOf(frame: Frame): { code: number; message: string } {
  assert.ok(frame.error, `帧缺 error: ${JSON.stringify(frame)}`);
  return frame.error as { code: number; message: string };
}

/** fake app-server：记录调用并返回预设响应。 */
function fakeAppServer(reply: unknown) {
  const calls: Array<{ method: string; params: unknown }> = [];
  return {
    calls,
    reply,
    call(method: string, params: unknown): Promise<unknown> {
      calls.push({ method, params });
      return Promise.resolve(reply);
    },
  };
}

function setup(reply: unknown) {
  const appServer = fakeAppServer(reply);
  const server = new IpcServer('test');
  registerThreadsHandlers(server, { appServer });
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
    appServer,
    send: (frame: Frame) => input.write(JSON.stringify(frame) + '\n'),
    next: (): Promise<string> => {
      const line = lines.shift();
      if (line !== undefined) return Promise.resolve(line);
      return new Promise((resolve) => waiters.push(resolve));
    },
  };
}

/** app-server 真实响应形态（2026-09-14 codex 0.153.4 实测裁剪）。 */
const rawReply = {
  data: [
    {
      id: '01a09fea-9952-7dd1-9fa0-07116133ba4d',
      sessionId: '01a09fea-9952-7dd1-9fa0-07116133ba4d',
      preview: '手机上发的消息',
      model: 'z-ai/glm-5.3-flash',
      reasoningEffort: 'medium',
      createdAt: 1789389347,
      updatedAt: 1789389373,
      status: { type: 'notLoaded' },
      path: 'C:\\Users\\x\\.codex\\sessions\\rollout-x.jsonl',
      cwd: 'C:\\secret\\workdir',
      gitInfo: { originUrl: 'https://github.com/example/repo.git' },
      cliVersion: '0.153.4',
      source: 'vscode',
      turns: [],
      name: '会话名',
    },
  ],
  nextCursor: '2026-09-14T20:35:47Z',
  backwardsCursor: null,
};

test('session/list：最小投影 + 分页游标透传', async () => {
  const { appServer, send, next } = setup(rawReply);
  send({ id: 1, method: 'session/list', params: { limit: 10, cursor: 'c-1', sessionId: 'sess-1' } });
  const res = resultOf(JSON.parse(await next()) as Frame);

  // 透传断言：method 正确、分页白名单、无关字段（sessionId）不透传
  assert.equal(appServer.calls.length, 1);
  assert.equal(appServer.calls[0].method, 'thread/list');
  assert.deepEqual(appServer.calls[0].params, { limit: 10, cursor: 'c-1' });

  // 投影断言（#114 验收字段一一对应）
  const threads = res.threads as Array<Record<string, unknown>>;
  assert.equal(threads.length, 1);
  assert.equal(threads[0].threadId, '01a09fea-9952-7dd1-9fa0-07116133ba4d');
  assert.equal(threads[0].preview, '手机上发的消息');
  assert.equal(threads[0].model, 'z-ai/glm-5.3-flash');
  assert.equal(threads[0].reasoningEffort, 'medium');
  assert.equal(threads[0].createdAt, 1789389347);
  assert.equal(threads[0].updatedAt, 1789389373);
  assert.deepEqual(threads[0].status, { type: 'notLoaded' });
  assert.equal(res.nextCursor, '2026-09-14T20:35:47Z');
  assert.equal(res.backwardsCursor, null);

  // 泄漏反向验收：序列化结果不含 path / cwd / gitInfo / cliVersion / source
  const serialized = JSON.stringify(res);
  for (const banned of ['path', 'cwd', 'gitInfo', 'cliVersion', 'vscode']) {
    assert.ok(!serialized.includes(banned), `响应不得包含 ${banned}: ${serialized}`);
  }
});

test('session/list：空参数透传空对象、无 id 条目跳过', async () => {
  const reply = { data: [{ preview: '无 id 条目' }, { id: '', preview: '空 id' }, rawReply.data[0]] };
  const { appServer, send, next } = setup(reply);
  send({ id: 2, method: 'session/list', params: {} });
  const res = resultOf(JSON.parse(await next()) as Frame);
  assert.deepEqual(appServer.calls[0].params, {});
  assert.equal((res.threads as unknown[]).length, 1);
});

test('session/list：响应形态不符显式失败（不静默半完成）', async () => {
  const { send, next } = setup({ unexpected: true });
  send({ id: 3, method: 'session/list', params: {} });
  const err = errorOf(JSON.parse(await next()) as Frame);
  assert.match(err.message, /形态不符/);
});
