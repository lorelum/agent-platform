/**
 * catalog 热载测试（#174）：hash 前置闭环、幂等跳过、参数非法拒绝、
 * 三类失败（hash 等待超时 / supervisorctl 失败 / 重连等待超时）→ -32000
 * （CP 侧统一落全量 pod 重建兜底）。
 */

import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { PassThrough } from 'node:stream';
import { IpcServer } from '../ipc/index.js';
import { registerReloadCatalog } from './reload-catalog.js';

type Frame = Record<string, unknown>;

/** 响应 result 窄化（Frame 的 value 是 unknown）。 */
function resultOf(frame: Frame): Record<string, unknown> {
  assert.ok(frame.result !== null && typeof frame.result === 'object', `帧缺 result: ${JSON.stringify(frame)}`);
  return frame.result as Record<string, unknown>;
}

/** 响应 error 窄化。 */
function errorOf(frame: Frame): { code: number; message: string } {
  assert.ok(frame.error !== null && typeof frame.error === 'object', `帧缺 error: ${JSON.stringify(frame)}`);
  return frame.error as { code: number; message: string };
}

const SUPERVISORCTL_ARGS = ['-c', '/etc/supervisor/supervisord.conf', 'restart', 'codex-app-server', 'paseo-daemon'];

type Harness = {
  send: (frame: Frame) => void;
  next: () => Promise<string>;
  /** supervisorctl 收到的参数序列。 */
  ctlCalls: string[][];
  /** 注入 supervisorctl 失败。 */
  ctlErr: Error | null;
  /** 重启后是否模拟 ws 重连成功（false = 制造重连超时）。 */
  connectOnRestart: boolean;
  /** 第 N 次 sleep 后才重连成功（模拟 stop 慢/退避节奏下的晚重连；0 = supervisorctl 返回即已连）。 */
  reconnectAfterSleeps: number;
  /** 注入 pod 内 catalog 文件内容。 */
  catalog: Buffer;
};

function setup(opts?: { hashWaitMs?: number; reconnectWaitMs?: number }): Harness {
  const h: Harness = {
    ctlCalls: [],
    ctlErr: null,
    connectOnRestart: true,
    reconnectAfterSleeps: 0,
    catalog: Buffer.from('{"models":[{"slug":"gpt-test"}]}'),
    send: () => undefined,
    next: () => Promise.resolve(''),
  };
  let connected = false;
  let sleeps = 0;
  const server = new IpcServer('test');
  registerReloadCatalog(server, {
    appServer: {
      get connected() {
        return connected;
      },
    },
    catalogFile: '/etc/codex-config/model-catalog.json',
    supervisorConfig: '/etc/supervisor/supervisord.conf',
    supervisorctl: async (args) => {
      h.ctlCalls.push(args);
      if (h.ctlErr) throw h.ctlErr;
      if (h.connectOnRestart && h.reconnectAfterSleeps === 0) connected = true;
    },
    readCatalog: () => h.catalog,
    sleep: (ms) => new Promise((resolve) => {
      setTimeout(resolve, Math.min(ms, 1)); // 测试假时钟：压平等待，超时判据不受影响
      sleeps += 1;
      if (h.reconnectAfterSleeps > 0 && sleeps >= h.reconnectAfterSleeps) connected = true;
    }),
    hashWaitMs: opts?.hashWaitMs ?? 50,
    reconnectWaitMs: opts?.reconnectWaitMs ?? 50,
    pollIntervalMs: 1,
  });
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
  h.send = (frame) => input.write(JSON.stringify(frame) + '\n');
  h.next = () => {
    const line = lines.shift();
    if (line !== undefined) return Promise.resolve(line);
    return new Promise((resolve) => waiters.push(resolve));
  };
  return h;
}

function sha(content: Buffer): string {
  return createHash('sha256').update(content).digest('hex');
}

test('hash 匹配 → 重启两程序 → 重连成功 → restarted:true', async () => {
  const h = setup();
  h.send({ id: 1, method: 'agent/reload-catalog', params: { catalogSHA256: sha(h.catalog) } });
  const res = resultOf(JSON.parse(await h.next()) as Frame);
  assert.equal(res.restarted, true);
  assert.deepEqual(h.ctlCalls, [SUPERVISORCTL_ARGS]);
});

test('同 hash 重入 → restarted:false，不再重启（幂等）', async () => {
  const h = setup();
  const want = sha(h.catalog);
  h.send({ id: 1, method: 'agent/reload-catalog', params: { catalogSHA256: want } });
  await h.next();
  h.send({ id: 2, method: 'agent/reload-catalog', params: { catalogSHA256: want } });
  const res = resultOf(JSON.parse(await h.next()) as Frame);
  assert.equal(res.restarted, false);
  assert.equal(h.ctlCalls.length, 1);
});

test('新 hash（内容变化）→ 再次重启', async () => {
  const h = setup();
  h.send({ id: 1, method: 'agent/reload-catalog', params: { catalogSHA256: sha(h.catalog) } });
  await h.next();
  h.catalog = Buffer.from('{"models":[{"slug":"gpt-test-2"}]}');
  h.send({ id: 2, method: 'agent/reload-catalog', params: { catalogSHA256: sha(h.catalog) } });
  const res = resultOf(JSON.parse(await h.next()) as Frame);
  assert.equal(res.restarted, true);
  assert.equal(h.ctlCalls.length, 2);
});

test('参数非法（缺失/非 64 位 hex）→ -32000，不触达 supervisorctl', async () => {
  const h = setup();
  h.send({ id: 1, method: 'agent/reload-catalog', params: {} });
  assert.equal(errorOf(JSON.parse(await h.next()) as Frame).code, -32000);
  h.send({ id: 2, method: 'agent/reload-catalog', params: { catalogSHA256: 'ZZZ' } });
  assert.equal(errorOf(JSON.parse(await h.next()) as Frame).code, -32000);
  assert.equal(h.ctlCalls.length, 0);
});

test('hash 等待超时 → -32000，不重启（防重读旧 catalog）', async () => {
  const h = setup();
  h.send({ id: 1, method: 'agent/reload-catalog', params: { catalogSHA256: 'a'.repeat(64) } });
  const err = errorOf(JSON.parse(await h.next()) as Frame);
  assert.equal(err.code, -32000);
  assert.match(err.message, /刷新超时/);
  assert.equal(h.ctlCalls.length, 0);
});

test('supervisorctl 失败 → -32000 上抛', async () => {
  const h = setup();
  h.ctlErr = new Error('supervisor rpc error');
  h.send({ id: 1, method: 'agent/reload-catalog', params: { catalogSHA256: sha(h.catalog) } });
  const err = errorOf(JSON.parse(await h.next()) as Frame);
  assert.equal(err.code, -32000);
  assert.match(err.message, /supervisor rpc error/);
});

test('重连等待超时（supervisorctl 成功但 ws 未回）→ -32000', async () => {
  const h = setup();
  h.connectOnRestart = false;
  h.send({ id: 1, method: 'agent/reload-catalog', params: { catalogSHA256: sha(h.catalog) } });
  const err = errorOf(JSON.parse(await h.next()) as Frame);
  assert.equal(err.code, -32000);
  assert.match(err.message, /重连超时/);
  assert.equal(h.ctlCalls.length, 1); // 重启已发生（进程侧状态由 CP 兜底收敛）
});

test('晚重连（stop 慢/退避节奏下第 N 次轮询才连上）仍在预算内 → restarted:true（v2.11 live 回归）', async () => {
  // 预算放大（50ms → 5s）：假时钟只压平 sleep（每轮 1ms），预算判据仍是
  // 真实墙钟（waitReconnected 用 Date.now）——默认 50ms 在 loaded runner 上
  // 单个 setTimeout(1ms) 就可能超支（2026-09-26 CI 实锤：两个 suite 并发
  // 跑同一自托管 runner，3 个轮询拖过预算 → 假超时失败）。轮询本身仍 1ms
  // 翻转，用例耗时不变；超时路径的用例继续用默认小预算快进快出。
  const h = setup({ reconnectWaitMs: 5_000 });
  h.reconnectAfterSleeps = 3; // supervisorctl 返回后 ws 尚未连上，等 3 个轮询周期才翻转
  h.send({ id: 1, method: 'agent/reload-catalog', params: { catalogSHA256: sha(h.catalog) } });
  const res = resultOf(JSON.parse(await h.next()) as Frame);
  assert.equal(res.restarted, true);
  assert.deepEqual(h.ctlCalls, [SUPERVISORCTL_ARGS]);
});
