/**
 * 断言纯函数的正 / 反向用例——验证「断言在错误数据上会失败」（review F1
 * 的故障注入要求），不花模型额度。
 *
 * 运行：node --test spike/s0-appserver-concurrency/
 */
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  BROADCAST_METHODS,
  classifyForeignEvents,
  evaluateInjection,
  firstBadJsonlLine,
  intervalsOverlap,
  mapThreadsToRollouts,
} from './assertions.mjs';

const n = (method, params) => ({ t: 0, method, params });

test('classifyForeignEvents：白名单广播（含对象嵌 id 形状）不算泄漏；无关 thread 不计入', () => {
  const { broadcast, leaked } = classifyForeignEvents(
    [
      n('thread/started', { thread: { id: 'th-foreign', status: 'idle' } }),
      n('account/rateLimits/updated', { threadId: 'th-foreign' }),
      n('thread/status/changed', { threadId: 'th-other' }),
    ],
    'th-foreign',
  );
  assert.equal(leaked.length, 0);
  assert.equal(broadcast.length, 2);
});

test('classifyForeignEvents（反向）：item/*、turn/* 串台 = 非预期泄漏', () => {
  const { leaked } = classifyForeignEvents(
    [
      n('item/agentMessage/delta', { threadId: 'th-foreign', delta: 'x' }),
      n('turn/completed', { threadId: 'th-foreign', turn: { id: 't1' } }),
      n('turn/completed', { threadId: 'th-own', turn: { id: 't2' } }),
    ],
    'th-foreign',
  );
  assert.deepEqual(
    leaked.map((x) => x.method),
    ['item/agentMessage/delta', 'turn/completed'],
  );
});

test('classifyForeignEvents（反向）：白名单之外的未知广播方法会被判泄漏（fail-closed，人工归类后更新白名单）', () => {
  const { leaked } = classifyForeignEvents(
    [n('thread/someNewBroadcast', { threadId: 'th-f' })],
    'th-f',
  );
  assert.equal(leaked.length, 1);
  assert.equal(BROADCAST_METHODS.has('thread/someNewBroadcast'), false);
});

test('intervalsOverlap：重叠为 true；边界相接 / 不相交为 false（反向）', () => {
  assert.equal(intervalsOverlap({ start: 0, end: 10 }, { start: 5, end: 15 }), true);
  assert.equal(intervalsOverlap({ start: 0, end: 5 }, { start: 5, end: 15 }), false);
  assert.equal(intervalsOverlap({ start: 20, end: 30 }, { start: 5, end: 15 }), false);
});

test('evaluateInjection：双标记齐全 ok；注入缺失被检出（反向）', () => {
  const ok = evaluateInjection('count…\nA-TAG\nB-TAG', 'A-TAG', 'B-TAG');
  assert.deepEqual(ok, { ownIncluded: true, injectedIncluded: true });
  const missingInjected = evaluateInjection('count…\nA-TAG', 'A-TAG', 'B-TAG');
  assert.equal(missingInjected.ownIncluded, true);
  assert.equal(missingInjected.injectedIncluded, false);
});

test('firstBadJsonlLine：好文件返回 null；坏行被检出（反向）', () => {
  assert.equal(firstBadJsonlLine('{"a":1}\n\n{"b":2}\n'), null);
  const bad = firstBadJsonlLine('{"a":1}\nnot-json{\n');
  assert.match(bad, /not-json/);
});

test('mapThreadsToRollouts：各 thread 命中独立文件，shared 为空', () => {
  const files = new Map([
    ['sessions/a.jsonl', '{"thread_id":"th-1"}'],
    ['sessions/b.jsonl', '{"thread_id":"th-2"}'],
    ['sessions/other.jsonl', '{"unrelated":true}'],
  ]);
  const { byThread, shared } = mapThreadsToRollouts(files, ['th-1', 'th-2']);
  assert.equal(shared.length, 0);
  assert.equal(byThread.get('th-1'), 'sessions/a.jsonl');
  assert.equal(byThread.get('th-2'), 'sessions/b.jsonl');
});

test('mapThreadsToRollouts（反向）：两 thread 内容写进同一文件 = shared 非空', () => {
  const files = new Map([
    ['sessions/merged.jsonl', '{"thread_id":"th-1"}\n{"thread_id":"th-2"}'],
  ]);
  const { byThread, shared } = mapThreadsToRollouts(files, ['th-1', 'th-2']);
  assert.equal(shared.length, 1);
  assert.equal(shared[0].rel, 'sessions/merged.jsonl');
  assert.deepEqual(shared[0].threadIds, ['th-1', 'th-2']);
  assert.equal(byThread.get('th-1'), 'sessions/merged.jsonl'); // 命中同一文件——隔离断言由 shared 拦截
});

test('mapThreadsToRollouts（反向）：thread 找不到文件 = null', () => {
  const files = new Map([['sessions/a.jsonl', '{"thread_id":"th-1"}']]);
  const { byThread } = mapThreadsToRollouts(files, ['th-1', 'th-404']);
  assert.equal(byThread.get('th-404'), null);
});
