/**
 * 断连对账测试（#126）：活性判据表驱动 + 对账三值动作
 * （active 保留 / terminal 收敛 / unknown 保守不动）+ 源失败 fail-closed。
 * 判据值取自 live 实测（2026-09-15：在飞 "active" / 终结 "systemError"）。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import { livenessFromThreadStatus, reconcileActiveTurns, type ReconcileBackend, type ReconcileSession } from './reconcile.js';

function fakeSession(threadId: string | null, active: boolean): ReconcileSession {
  return {
    getThreadId: () => threadId,
    hasActiveTurn: () => active,
  };
}

function fakeBackend(statuses: Array<{ id: string; status?: unknown }>): ReconcileBackend & { calls: number } {
  return {
    calls: 0,
    call(method, params) {
      this.calls++;
      assert.equal(method, 'thread/list');
      assert.deepEqual(params, { limit: 50 });
      return Promise.resolve({ data: statuses });
    },
  };
}

test('livenessFromThreadStatus 表驱动', () => {
  const cases: Array<{ status: unknown; want: 'active' | 'terminal' | 'unknown' }> = [
    { status: { type: 'active', activeFlags: [] }, want: 'active' },
    { status: { type: 'systemError' }, want: 'terminal' }, // live 实测：正常完成亦标 systemError
    { status: { type: 'notLoaded' }, want: 'terminal' }, // live 实测：app-server 重启后 rollout 恢复态——turn 必死
    { status: { type: 'idle' }, want: 'terminal' },
    { status: { type: 'completed' }, want: 'terminal' },
    { status: { type: 'weirdFutureValue' }, want: 'unknown' }, // 未识别值保守不动
    { status: { activeFlags: [] }, want: 'unknown' }, // 缺 type
    { status: 'active', want: 'unknown' }, // 非对象
    { status: null, want: 'unknown' },
    { status: undefined, want: 'unknown' }, // thread 不在列表（map.get 缺省）
  ];
  for (const tc of cases) {
    assert.equal(livenessFromThreadStatus(tc.status), tc.want, JSON.stringify(tc.status));
  }
});

test('对账：终结收敛 / 活跃保留 / 未识别暂缓（混合一轮）', async () => {
  const backend = fakeBackend([
    { id: 'th-dead', status: { type: 'systemError' } },
    { id: 'th-alive', status: { type: 'active', activeFlags: [] } },
    { id: 'th-weird', status: { type: 'futureShape' } },
    // th-missing 不在列表
  ]);
  const sessions = new Map<string, ReconcileSession>([
    ['s-dead', fakeSession('th-dead', true)],
    ['s-alive', fakeSession('th-alive', true)],
    ['s-weird', fakeSession('th-weird', true)],
    ['s-missing', fakeSession('th-missing', true)],
    ['s-idle-session', fakeSession('th-alive', false)], // 无在飞 turn：不参与
  ]);
  const settled: Array<{ sessionId: string; reason: string }> = [];
  const logs: string[] = [];
  const n = await reconcileActiveTurns(
    backend,
    sessions,
    (sessionId, reason) => settled.push({ sessionId, reason }),
    (msg) => logs.push(msg),
  );
  assert.equal(n, 1);
  assert.equal(settled.length, 1);
  assert.equal(settled[0].sessionId, 's-dead');
  assert.match(settled[0].reason, /th-dead/);
  assert.match(settled[0].reason, /resume/);
  assert.equal(logs.length, 2); // weird + missing 各一条暂缓日志
  assert.match(logs.join('\n'), /th-weird/);
  assert.match(logs.join('\n'), /th-missing/);
  assert.equal(backend.calls, 1); // 一轮一次 thread/list
});

test('重启场景：被杀 turn 的 thread 为 notLoaded → 收敛（live 2026-09-16）', async () => {
  // app-server 重启后 thread/list 从 rollout 恢复，status.type="notLoaded"
  // ——修复前该值未入终态集合，对账暂缓收敛、会话永久搁浅（live 复现）
  const backend = fakeBackend([{ id: 'th-killed', status: { type: 'notLoaded' } }]);
  const settled: string[] = [];
  const n = await reconcileActiveTurns(
    backend,
    new Map([['s-killed', fakeSession('th-killed', true)]]),
    (sessionId) => settled.push(sessionId),
    () => {},
  );
  assert.equal(n, 1);
  assert.deepEqual(settled, ['s-killed']);
});

test('对账：无在飞会话则零调用', async () => {
  const backend = fakeBackend([]);
  const settled: string[] = [];
  const n = await reconcileActiveTurns(
    backend,
    new Map([['s', fakeSession('th-1', false)]]),
    (sessionId) => settled.push(sessionId),
    () => {},
  );
  assert.equal(n, 0);
  assert.equal(settled.length, 0);
  assert.equal(backend.calls, 0);
});

test('对账：thread/list 失败 fail-closed（不收敛任何会话）', async () => {
  const backend: ReconcileBackend = {
    call: () => Promise.reject(new Error('ws 不可用')),
  };
  const settled: string[] = [];
  const logs: string[] = [];
  const n = await reconcileActiveTurns(
    backend,
    new Map([['s', fakeSession('th-1', true)]]),
    (sessionId) => settled.push(sessionId),
    (msg) => logs.push(msg),
  );
  assert.equal(n, 0);
  assert.equal(settled.length, 0);
  assert.equal(logs.length, 1);
  assert.match(logs[0], /thread\/list 失败/);
});

test('对账：turnActive 但 threadId 缺失（防御）跳过不收敛', async () => {
  const backend = fakeBackend([]);
  const settled: string[] = [];
  const n = await reconcileActiveTurns(
    backend,
    new Map([['s', fakeSession(null, true)]]),
    (sessionId) => settled.push(sessionId),
    () => {},
  );
  assert.equal(n, 0);
  assert.equal(settled.length, 0);
});

test('对账：响应形态畸形（无 data 数组）= 全 unknown 不收敛', async () => {
  const backend: ReconcileBackend = { call: () => Promise.resolve({ nope: true }) };
  const settled: string[] = [];
  const n = await reconcileActiveTurns(
    backend,
    new Map([['s', fakeSession('th-1', true)]]),
    (sessionId) => settled.push(sessionId),
    () => {},
  );
  assert.equal(n, 0);
  assert.equal(settled.length, 0);
});
