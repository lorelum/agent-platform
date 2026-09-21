/**
 * CodexSession 事件路由测试（turn 终结语义，#182 live 发现的缺口修复）：
 * codex 0.153.4 不存在 turn/failed 通知（二进制 0 处），失败 turn 也走
 * turn/completed 携带 turn.status="failed" + turn.error（协议生成 schema：
 * Turn.error「Only populated when the Turn's status is failed」）。
 * 修前 live 后果：401/502 失败一律 session.ended(completed)。
 * 判据值出处：live 双故障注入（#182 评论 2026-09-21）+ codex 仓库
 * rust-v0.153.4 生成 schema（TurnStatus/Turn/TurnCompletedNotification.ts）。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import { CodexSession } from './session.js';
import type { AppServerBackend } from './appserver.js';

type NotificationHandler = (params: unknown) => void;

/** 最小 fake 后端：捕获通知注册，供测试注入事件。 */
function fakeBackend(): AppServerBackend & {
  handlers: Map<string, NotificationHandler[]>;
  emit(method: string, params: unknown): void;
} {
  const handlers = new Map<string, NotificationHandler[]>();
  return {
    handlers,
    connected: true,
    async startThread() {
      return 'th-1';
    },
    async startTurn() {
      /* 事件异步流回 */
    },
    async steer() {
      /* 未用 */
    },
    async interrupt() {
      /* 未用 */
    },
    async call() {
      return {};
    },
    onNotification(method, handler) {
      const list = handlers.get(method) ?? [];
      list.push(handler);
      handlers.set(method, list);
    },
    onReconnected() {
      /* 未用 */
    },
    stop() {
      /* 未用 */
    },
    emit(method, params) {
      for (const h of handlers.get(method) ?? []) h(params);
    },
  };
}

type Collected = {
  started: string[];
  ended: number;
  errors: Array<{ message: string; source: 'turn' | 'start' }>;
};

function collect(session: CodexSession): Collected {
  const out: Collected = { started: [], ended: 0, errors: [] };
  void session.start(
    { input: 'hi' },
    {
      onStarted: (threadId) => out.started.push(threadId),
      onDelta: () => {},
      onEnded: () => out.ended++,
      onError: (err, source) => out.errors.push({ message: err.message, source }),
    },
  );
  return out;
}

test('turn/completed status=failed（带 error）→ onError(turn)：失败不再被记成 completed', async () => {
  const backend = fakeBackend();
  const session = new CodexSession(backend);
  const out = collect(session);
  await new Promise((r) => setTimeout(r, 0)); // 等 startThread 微任务完成

  backend.emit('turn/completed', {
    threadId: 'th-1',
    turn: {
      status: 'failed',
      // live 实测形态（502 注入）：网关信封嵌在 message——#187 透传据此命中
      error: { message: 'unexpected status 502 Bad Gateway: {"code":"upstream_unavailable","message":"上游不可用"}' },
    },
  });

  assert.equal(out.ended, 0);
  assert.equal(out.errors.length, 1);
  assert.equal(out.errors[0].source, 'turn');
  assert.match(out.errors[0].message, /upstream_unavailable/);
  assert.equal(session.hasActiveTurn(), false);
});

test('turn/completed status=completed → onEnded（成功路径零变化）', async () => {
  const backend = fakeBackend();
  const out = collect(new CodexSession(backend));
  await new Promise((r) => setTimeout(r, 0));

  backend.emit('turn/completed', { threadId: 'th-1', turn: { status: 'completed', error: null } });

  assert.equal(out.ended, 1);
  assert.equal(out.errors.length, 0);
});

test('turn/completed status=interrupted → onEnded（用户打断不是失败，维持原语义）', async () => {
  const backend = fakeBackend();
  const out = collect(new CodexSession(backend));
  await new Promise((r) => setTimeout(r, 0));

  backend.emit('turn/completed', { threadId: 'th-1', turn: { status: 'interrupted', error: null } });

  assert.equal(out.ended, 1);
  assert.equal(out.errors.length, 0);
});

test('failed 但 error.message 缺失 → 兜底 "turn failed"，仍走 onError(turn)', async () => {
  const backend = fakeBackend();
  const out = collect(new CodexSession(backend));
  await new Promise((r) => setTimeout(r, 0));

  backend.emit('turn/completed', { threadId: 'th-1', turn: { status: 'failed' } });

  assert.deepEqual(out.errors, [{ message: 'turn failed', source: 'turn' }]);
});

test('他 thread 的通知不过来（threadId 过滤不回归）', async () => {
  const backend = fakeBackend();
  const out = collect(new CodexSession(backend));
  await new Promise((r) => setTimeout(r, 0));

  backend.emit('turn/completed', { threadId: 'th-other', turn: { status: 'failed', error: { message: 'x' } } });

  assert.equal(out.ended, 0);
  assert.equal(out.errors.length, 0);
});

test('启动异常（thread/start 拒绝）→ onError(start)：结果未知路径不回归', async () => {
  const backend = fakeBackend();
  backend.startThread = async () => {
    throw new Error('thread/start rpc timeout');
  };
  const out = collect(new CodexSession(backend));
  await new Promise((r) => setTimeout(r, 0));

  assert.deepEqual(out.errors, [{ message: 'thread/start rpc timeout', source: 'start' }]);
});
