/**
 * 断言纯函数的正 / 反向用例——验证「断言在错误数据上会失败」（review F1
 * 的故障注入要求），不花模型额度。
 *
 * 运行：node --test spike/s0-appserver-concurrency/assertions.test.mjs
 */
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  BROADCAST_METHODS,
  classifyForeignEvents,
  evaluateInjection,
  firstBadJsonlLine,
  intervalsOverlap,
  verifyRollouts,
} from './assertions.mjs';
import { waitTurnEndAny, WsAppServerClient } from './client.mjs';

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

test('verifyRollouts：干净 fixture 通过，两 thread 各命中独立文件，窗口 jsonl 全解析', () => {
  const disk = new Map([
    ['s1/a.jsonl', '{"thread_id":"th-A"}\n{"more":1}'], // S1 既有文件（S4 窗口 changed）
    ['s4/s.jsonl', '{"thread_id":"th-S"}'],              // S4 新增文件
  ]);
  const r = verifyRollouts({
    readText: (rel) => disk.get(rel),
    candidateRels: [...disk.keys()],
    s4WindowRels: [...disk.keys()],
    threadIds: ['th-A', 'th-S'],
  });
  assert.equal(r.byThread.get('th-A'), 's1/a.jsonl');
  assert.equal(r.byThread.get('th-S'), 's4/s.jsonl');
  assert.equal(r.s4JsonlTotal, 2);
  assert.equal(r.s4JsonlParsed, 2);
});

test('verifyRollouts（反向·三轮 F1 场景）：既有文件 S4 并发追加坏行——定位阶段拿到旧快照也不放过', () => {
  // 对抗构造：threadA 的 rollout 首次读取（窗口扫描/定位阶段）返回 S4 前的干净旧快照，
  // 磁盘最终内容已含并发追加的坏行——最终内容重读必须抓住（证明校验不依赖候选快照时机）
  const staleOnce = new Map([['s1/a.jsonl', '{"thread_id":"th-A"}']]);
  const disk = new Map([
    ['s1/a.jsonl', '{"thread_id":"th-A"}\nBROKEN-not-json{'],
    ['s4/s.jsonl', '{"thread_id":"th-S"}'],
  ]);
  const seen = new Set();
  const readText = (rel) => {
    if (staleOnce.has(rel) && !seen.has(rel)) {
      seen.add(rel);
      return staleOnce.get(rel);
    }
    return disk.get(rel);
  };
  assert.throws(
    () => verifyRollouts({ readText, candidateRels: [...disk.keys()], s4WindowRels: [...disk.keys()], threadIds: ['th-A', 'th-S'] }),
    /最终全文存在坏行/,
  );
});

test('verifyRollouts（反向）：S4 窗口内坏 jsonl（含 changed 文件）直接 FAIL', () => {
  const disk = new Map([
    ['s1/a.jsonl', '{"thread_id":"th-A"}'],
    ['s4/s.jsonl', '{"thread_id":"th-S"}\n{broken'], // 窗口新增文件损坏
  ]);
  assert.throws(
    () => verifyRollouts({ readText: (rel) => disk.get(rel), candidateRels: [...disk.keys()], s4WindowRels: [...disk.keys()], threadIds: ['th-A', 'th-S'] }),
    /S4 并发窗口 rollout 存在坏行/,
  );
});

test('startTurn（回归·协议形状漂移）：响应缺 turn.id 直接 FAIL，不静默降级', async () => {
  // review 四轮 F1：turn/start 响应形状漂移（缺/变 turn.id）时若不校验，
  // 调用方传 undefined 会让终态等待退化成"匹配同 thread 任意 turn 完成事件"——假绿
  const peer = new WsAppServerClient('t');
  peer.sendRaw = (m) => {
    queueMicrotask(() => peer.handleLine(JSON.stringify({ id: m.id, result: { turn: {} } })));
  };
  await assert.rejects(peer.startTurn('T', 'x'), /missing turn\.id/);
});

test('waitTurnEndAny：非 string turnId 立即抛错（必填，杜绝任意终态匹配降级）', async () => {
  const peer = { name: 'p', notifications: [] };
  await assert.rejects(waitTurnEndAny([peer], 'T', 0, 't', 100, undefined), /turnId/);
});

test('verifyRollouts（回归·真实跑误报）：共享状态库 WAL 含多 thread 引用不参与 rollout 隔离断言', () => {
  // 2026-09-09 全量跑实测：S4 窗口 changed 里的 state_N.sqlite-wal 含双方 threadId，
  // 触发"未隔离"误报 FAIL——共享状态库合法含多 thread 引用，隔离断言只针对 *.jsonl rollout
  const disk = new Map([
    ['s1/a.jsonl', '{"thread_id":"th-A"}'],
    ['s4/s.jsonl', '{"thread_id":"th-S"}'],
    ['state_5.sqlite-wal', '\x00\x01binary pages referencing th-A and th-S\x00'],
  ]);
  const r = verifyRollouts({
    readText: (rel) => disk.get(rel),
    candidateRels: [...disk.keys()],
    s4WindowRels: [...disk.keys()],
    threadIds: ['th-A', 'th-S'],
  });
  assert.equal(r.byThread.get('th-A'), 's1/a.jsonl');
  assert.equal(r.byThread.get('th-S'), 's4/s.jsonl');
});

test('waitTurnEndAny（回归·同毫秒误匹配）：sinceSeq 相等的历史事件不匹配，只认 seq 更大的新事件', async () => {
  // 2026-09-09 实测触发：3a 的完成事件与 3b 的 since 落在同一毫秒，n.t >= since 放行了历史事件，
  // 导致 3b 提前放行。seq 因果序（严格大于）杜绝此类错位。两事件用同一 turn id，
  // 使本用例只考察 seq 维度（turn-id 维度由「终态错配」用例覆盖）。
  const peer = {
    name: 'p',
    notifications: [{ seq: 7, t: 1, method: 'turn/completed', params: { threadId: 'T', turn: { id: 'same' } } }],
  };
  setTimeout(() => {
    peer.notifications.push({ seq: 8, t: 2, method: 'turn/completed', params: { threadId: 'T', turn: { id: 'same' } } });
  }, 50);
  const { hit } = await waitTurnEndAny([peer], 'T', 7, 'test', 3000, 'same');
  assert.equal(hit.seq, 8); // 命中的是 seq 更大的新事件，而非同 turn 的历史事件
});

test('waitTurnEndAny（回归·终态错配）：turnId 不符的完成事件不匹配（超时 FAIL）', async () => {
  // 2026-09-09 实测触发：S4 等自己 turn 的完成，却匹配到了仍在运行的前序 turn 的完成事件。
  const peer = {
    name: 'p',
    notifications: [{ seq: 9, t: 1, method: 'turn/completed', params: { threadId: 'T', turn: { id: 'someone-else' } } }],
  };
  await assert.rejects(waitTurnEndAny([peer], 'T', 7, 'test', 250, 'expected-turn'), /timeout/);
});

test('waitTurnEndAny：turn/failed 直接抛错', async () => {
  const peer = {
    name: 'p',
    notifications: [{ seq: 9, t: 1, method: 'turn/failed', params: { threadId: 'T', turn: { id: 'expected' } } }],
  };
  await assert.rejects(waitTurnEndAny([peer], 'T', 7, 'test', 250, 'expected'), /turn\/failed/);
});

test('verifyRollouts（反向）：两 thread 内容写进同一文件 = 未隔离 FAIL', () => {
  const disk = new Map([
    ['merged.jsonl', '{"thread_id":"th-A"}\n{"thread_id":"th-S"}'],
  ]);
  assert.throws(
    () => verifyRollouts({ readText: (rel) => disk.get(rel), candidateRels: [...disk.keys()], s4WindowRels: [...disk.keys()], threadIds: ['th-A', 'th-S'] }),
    /未按 thread 隔离/,
  );
});

test('verifyRollouts（反向）：thread 找不到 rollout 文件 FAIL', () => {
  const disk = new Map([['s1/a.jsonl', '{"thread_id":"th-A"}']]);
  assert.throws(
    () => verifyRollouts({ readText: (rel) => disk.get(rel), candidateRels: [...disk.keys()], s4WindowRels: [...disk.keys()], threadIds: ['th-A', 'th-404'] }),
    /未在候选文件中找到/,
  );
});
