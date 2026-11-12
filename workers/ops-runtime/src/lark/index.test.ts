import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { setImmediate } from 'node:timers/promises';
import { IpcServer } from '../ipc/index.js';
import { registerLarkOperations } from './index.js';

function record(v: unknown): v is Record<string, unknown> { return typeof v === 'object' && v !== null && !Array.isArray(v); }
function hash(value: string) { return createHash('sha256').update(value).digest('hex'); }

test('Lark observes dynamic revisions, missing projection and native adoption without startup selection', async (t) => {
  const server = new IpcServer('lark-projection');
  let selection: unknown = { configId: 'lark-000000000001', appId: 'cli_A', brand: 'feishu', revision: 'revision-A' };
  let nativeApp = 'cli_A';
  const stop = registerLarkOperations(server, {
    read: async () => { if (!record(selection)) throw new Error('ENOENT'); return JSON.stringify({ ...selection, revision: hash(String(selection.revision)) }); },
    run: async () => ({ ok: true, value: { appId: nativeApp, defaultAs: 'bot', identities: { user: { status: 'missing', access_token: 'must-not-cross-ipc' } } } }),
    login: () => { throw new Error('unexpected login'); },
  });
  t.after(stop);
  async function status(configId: string, appId: string, revision: string) {
    const handler = server.handlers.get('lark/status'); assert.ok(handler);
    const out: unknown = await handler({ configId, appId, revision: hash(revision) }, 1); assert.ok(record(out)); return out;
  }
  assert.equal((await status('lark-000000000001', 'cli_A', 'revision-A')).ready, true);
  selection = { configId: 'lark-000000000002', appId: 'cli_B', brand: 'lark', revision: 'revision-B' };
  assert.equal((await status('lark-000000000001', 'cli_A', 'revision-A')).delivery, 'unknown');
  assert.equal((await status('lark-000000000002', 'cli_B', 'revision-B')).adoption, 'failed');
  nativeApp = 'cli_B';
  const adopted = await status('lark-000000000002', 'cli_B', 'revision-B');
  assert.equal(adopted.adoption, 'succeeded');
  assert.equal(JSON.stringify(adopted).includes('must-not-cross-ipc'), false);
  selection = { configId: '', appId: '', brand: '', revision: 'removed' };
  const removed = await status('', '', 'removed'); assert.equal(removed.delivery, 'succeeded'); assert.equal(removed.ready, false);
  selection = undefined;
  assert.equal((await status('', '', 'removed')).supported, false);
});

test('Lark pending login blocks switches, cancellation waits for child close and strips private authorization fields', { timeout: 10_000 }, async (t) => {
  const server = new IpcServer('lark-login');
  const params = { configId: 'lark-000000000001', appId: 'cli_A', revision: hash('revision-A'), attemptId: '11111111-1111-1111-1111-111111111111', scopes: ['im:chat:readonly'] };
  let starts = 0;
  const stop = registerLarkOperations(server, {
    read: async () => JSON.stringify({ ...params, brand: 'feishu' }),
    run: async () => ({ ok: true, value: { appId: params.appId, defaultAs: 'bot', identities: { user: { status: 'ready' } } } }),
    login: () => {
      starts++;
      // Keep a real native-like process alive until cancellation, not a timed wait.
      return spawn(process.execPath, ['-e', `console.log(JSON.stringify({event:'device_authorization',user_code:'ABCD',verification_uri:'https://accounts.feishu.cn/verify',device_code:'must-not-cross-ipc',access_token:'must-not-cross-ipc'}));process.stdin.resume();`], { stdio: ['pipe', 'pipe', 'ignore'] });
    },
  });
  t.after(stop);
  async function call(method: string) {
    const handler = server.handlers.get(`lark/${method}`); assert.ok(handler);
    const out: unknown = await handler(method === 'status' ? {} : params, 1); assert.ok(record(out)); return out;
  }
  assert.equal((await call('status')).busy, false);
  await call('login');
  let authorization;
  do { await setImmediate(); authorization = await call('authorization'); } while (authorization.state === 'starting');
  assert.equal(authorization.state, 'waiting'); assert.equal(JSON.stringify(authorization).includes('must-not-cross-ipc'), false);
  assert.equal((await call('status')).busy, true);
  await assert.rejects(call('logout'), /lark-login-busy/);
  const cancelled = await call('cancel'); assert.equal(cancelled.state, 'cancelled'); assert.equal(cancelled.reason, 'interrupted-write-unconfirmed');
  assert.equal((await call('status')).busy, false);
  await call('login'); assert.equal(starts, 1);
});

test('Lark preserves partial authorization despite nonzero native exit', { timeout: 10_000 }, async (t) => {
  const server = new IpcServer('lark-partial');
  const params = { configId: 'lark-000000000001', appId: 'cli_A', revision: hash('revision-A'), attemptId: '22222222-2222-2222-2222-222222222222', scopes: ['im:chat:readonly', 'offline_access'] };
  const stop = registerLarkOperations(server, {
    read: async () => JSON.stringify({ ...params, brand: 'feishu' }),
    run: async () => ({ ok: true, value: { appId: params.appId, defaultAs: 'bot', identities: { user: { status: 'ready' } } } }),
    login: () => spawn(process.execPath, ['-e', `console.log(JSON.stringify({event:'authorization_complete',granted:['im:chat:readonly'],missing:['offline_access'],refresh_token_issued:false}));process.exitCode=1;`], { stdio: ['ignore', 'pipe', 'ignore'] }),
  });
  t.after(stop);
  const login = server.handlers.get('lark/login'), authorization = server.handlers.get('lark/authorization');
  assert.ok(login); assert.ok(authorization);
  await login(params, 1);
  let out: unknown;
  do { await setImmediate(); out = await authorization(params, 2); assert.ok(record(out)); } while (out.state === 'starting' || !out.native);
  assert.equal(out.state, 'partial'); assert.deepEqual(out.missing, ['offline_access']); assert.deepEqual(out.granted, ['im:chat:readonly']); assert.equal(out.refreshTokenIssued, false);
});
