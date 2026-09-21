/**
 * session.error 载荷分类测试（#187 期1）：
 * - 来源维度分类：turn→terminal / start→unknown / reconcile→unknown
 * - 网关错误码子串透传（upstream_timeout / upstream_unavailable）
 * - reconcile 不做网关码嗅探（自产文本，历史残留不构成证据）
 * 分类依据 = 发射来源，不猜测 message 语义；枚举封闭集与 ipc.schema.json 同步。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import { sessionErrorPayload, type SessionErrorCode } from './errors.js';

const ALL_CODES: SessionErrorCode[] = ['upstream_timeout', 'upstream_unavailable', 'retriable', 'unknown', 'terminal'];

test('产出码恒在封闭枚举内（任意来源 × 消息形态；集合与 ipc.schema.json 同步维护）', () => {
  const messages = ['', 'plain failure', 'upstream_timeout', 'upstream_unavailable', 'mixed upstream_timeout and more', '502 bad gateway'];
  for (const source of ['turn', 'start', 'reconcile'] as const) {
    for (const message of messages) {
      assert.ok(ALL_CODES.includes(sessionErrorPayload(source, message).code), `${source} × ${message}`);
    }
  }
});

test('turn 来源：确定失败 → terminal；网关码子串 → 透传', () => {
  assert.deepEqual(sessionErrorPayload('turn', 'model refused to answer'), { code: 'terminal', message: 'model refused to answer' });
  // 网关 errorHandler 信封（proxy.go）：HTTP 504/502，code 嵌在 codex 回传的响应文本里
  assert.deepEqual(
    sessionErrorPayload('turn', 'stream error: unexpected status 504 Gateway Timeout: {"code":"upstream_timeout","message":"上游响应超时"}'),
    { code: 'upstream_timeout', message: 'stream error: unexpected status 504 Gateway Timeout: {"code":"upstream_timeout","message":"上游响应超时"}' },
  );
  assert.deepEqual(
    sessionErrorPayload('turn', 'unexpected status 502: {"code":"upstream_unavailable","message":"上游不可用"}'),
    { code: 'upstream_unavailable', message: 'unexpected status 502: {"code":"upstream_unavailable","message":"上游不可用"}' },
  );
});

test('start 来源：RPC 拒绝与传输失败不可分 → unknown（结果未知，勿归 terminal）', () => {
  assert.deepEqual(sessionErrorPayload('start', 'thread/start rpc timeout'), { code: 'unknown', message: 'thread/start rpc timeout' });
  // 网关码在启动路径同样透传（请求确实到了网关并被拒）
  assert.equal(sessionErrorPayload('start', '504 {"code":"upstream_timeout"}').code, 'upstream_timeout');
});

test('reconcile 来源：恒 unknown（#182 拍板）——turn 终态在断连黑洞里，可能已计费/已触发工具副作用', () => {
  assert.equal(
    sessionErrorPayload('reconcile', 'turn 终结于 app-server 断连窗口（thread th_1 终态），结果未确认，可经 threadId resume').code,
    'unknown',
  );
  // 不做网关码嗅探：reason 是本进程自产文本，历史残留的网关码字样不构成当前失败的证据
  assert.equal(sessionErrorPayload('reconcile', '断连窗口遗留 upstream_timeout 字样').code, 'unknown');
});

test('retriable 期 1 无发射点——枚举占位（期 2/3 启用），本函数不得产出', () => {
  for (const source of ['turn', 'start', 'reconcile'] as const) {
    for (const message of ['', 'retry me', 'plz retriable']) {
      assert.notEqual(sessionErrorPayload(source, message).code, 'retriable');
    }
  }
});
