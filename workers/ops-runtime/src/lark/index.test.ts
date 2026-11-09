import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setImmediate } from 'node:timers/promises';
import { IpcServer } from '../ipc/index.js';
import { withNativeWriter } from '../native-writer.js';
import { registerLarkOperations, type LarkDeps } from './index.js';

function record(v: unknown): v is Record<string, unknown> { return typeof v === 'object' && v !== null && !Array.isArray(v); }

// A real child writes before cancellation. Readback must report that state rather
// than equating cancellation/nonzero exit with an untouched native directory.
test('Lark cancellation rereads committed state, releases other writers, and never replays a login', { timeout: 10_000 }, async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'ap-lark-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const server = new IpcServer('lark-test');
  const configId = 'lark-000000000001', appId = 'cli_test';
  const params = { configId, appId, secretRevision: 'revision', attemptId: '11111111-1111-1111-1111-111111111111', scopes: ['im:chat:readonly'] };
  let starts = 0, logouts = 0;
  const deps: LarkDeps = {
    env: { PLATFORM_LARK_CONFIG_ID: configId, PLATFORM_LARK_APP_ID: appId, LARKSUITE_CLI_CONFIG_DIR: root },
    read: async (path) => path.endsWith('/revision') ? 'revision' : JSON.stringify({ currentApp: configId, apps: [{ appId, defaultAs: 'bot', appSecret: { source: 'file', id: '/etc/platform-lark/app-secret' } }] }),
    run: async (args) => {
      if (args[0] === '--version') return { ok: true, value: 'lark-cli 1.0.99' };
      if (args[1] === 'logout') logouts++;
      let loggedIn = false; try { loggedIn = (await readFile(join(root, 'committed'), 'utf8')) === 'user'; } catch { /* initially missing */ }
      return { ok: true, value: { appId, defaultAs: 'bot', identity: loggedIn ? 'user' : 'bot', identities: { bot: { status: 'ready', available: true }, user: { status: loggedIn ? 'ready' : 'missing', available: loggedIn } } } };
    },
    login: () => {
      starts++;
      return spawn(process.execPath, ['-e', `require('fs').writeFileSync(process.argv[1], 'user'); console.log(JSON.stringify({event:'device_authorization', user_code:'ABCD', verification_uri_complete:'https://accounts.feishu.cn/verify?code=ABCD', device_code:'must-not-cross-ipc', access_token:'must-not-cross-ipc'})); setInterval(()=>{},1000);`, join(root, 'committed')], { stdio: ['ignore', 'pipe', 'ignore'] });
    },
  };
  const stop = registerLarkOperations(server, deps); t.after(stop);
  async function call(method: string, input = params): Promise<Record<string, unknown>> {
    const handler = server.handlers.get(`lark/${method}`); assert.ok(handler);
    const result: unknown = await handler(input, 1); assert.ok(record(result)); return result;
  }
  const before = await call('status'); assert.ok(record(before.bot)); assert.equal(before.bot.available, true); assert.ok(record(before.user)); assert.equal(before.user.status, 'missing');
  await call('login');
  let waiting: Record<string, unknown>;
  do { await setImmediate(); waiting = await call('authorization'); } while (waiting.state === 'starting');
  assert.equal(waiting.state, 'waiting');
  assert.equal(JSON.stringify(waiting).includes('must-not-cross-ipc'), false);
  assert.equal(await withNativeWriter(server, async () => 'other-native-operation'), 'other-native-operation');
  await assert.rejects(call('logout'), /lark-login-busy/);
  const cancelled = await call('cancel');
  assert.equal(cancelled.state, 'cancelled');
  assert.equal(cancelled.reason, 'interrupted-write-unconfirmed');
  assert.ok(record(cancelled.native)); assert.ok(record(cancelled.native.user)); assert.equal(cancelled.native.user.status, 'ready');
  assert.ok(record(cancelled.native.bot)); assert.equal(cancelled.native.bot.available, true);
  assert.equal(cancelled.native.defaultAs, 'bot');
  await call('login'); assert.equal(starts, 1); assert.equal(logouts, 0);
});

test('Lark preserves partial authorization despite nonzero native exit', { timeout: 10_000 }, async (t) => {
  const server = new IpcServer('lark-partial');
  const params = { configId: 'lark-000000000001', appId: 'cli_test', secretRevision: 'revision', attemptId: '22222222-2222-2222-2222-222222222222', scopes: ['im:chat:readonly', 'offline_access'] };
  const stop = registerLarkOperations(server, {
    env: { PLATFORM_LARK_CONFIG_ID: params.configId, PLATFORM_LARK_APP_ID: params.appId, LARKSUITE_CLI_CONFIG_DIR: '/native' },
    read: async (path) => path.endsWith('/revision') ? 'revision' : JSON.stringify({ currentApp: params.configId, apps: [{ appId: params.appId, defaultAs: 'bot', appSecret: { source: 'file', id: '/etc/platform-lark/app-secret' } }] }),
    run: async (args) => args[0] === '--version' ? { ok: true, value: 'lark-cli 1.0.99' } : { ok: true, value: { appId: params.appId, defaultAs: 'bot', identities: { bot: { status: 'ready', available: true }, user: { status: 'ready', available: true } } } },
    login: () => spawn(process.execPath, ['-e', `console.log(JSON.stringify({event:'authorization_complete', granted:['im:chat:readonly'], missing:['offline_access'], refresh_token_issued:false})); process.exitCode=1;`], { stdio: ['ignore', 'pipe', 'ignore'] }),
  });
  t.after(stop);
  const login = server.handlers.get('lark/login'), status = server.handlers.get('lark/authorization'); assert.ok(login); assert.ok(status);
  await login(params, 1);
  let out: unknown;
  do { await setImmediate(); out = await status(params, 2); assert.ok(record(out)); } while (out.state === 'starting' || !out.native);
  assert.equal(out.state, 'partial'); assert.deepEqual(out.missing, ['offline_access']); assert.deepEqual(out.granted, ['im:chat:readonly']); assert.equal(out.refreshTokenIssued, false);
});

test('Lark logout rejects profile drift and preserves other users when credentials are unavailable', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'ap-lark-logout-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const path = join(root, 'config.json');
  const params = { configId: 'lark-000000000001', appId: 'cli_appA' };
  const config = { currentApp: 'other', apps: [
    { name: params.configId, appId: params.appId, appSecret: { source: 'file', id: '/missing-secret' }, users: [{ userOpenId: 'user-A' }] },
    { name: 'other', appId: 'cli_appB', users: [{ userOpenId: 'user-B' }] },
  ] };
  const original = structuredClone(config);
  await writeFile(path, JSON.stringify(config), { mode: 0o600 });
  const server = new IpcServer('lark-logout');
  let logouts = 0;
  const stop = registerLarkOperations(server, {
    env: { PLATFORM_LARK_CONFIG_ID: params.configId, PLATFORM_LARK_APP_ID: params.appId, LARKSUITE_CLI_CONFIG_DIR: root },
    read: (file) => readFile(file, 'utf8'),
    run: async (args) => {
      if (args[0] !== 'auth' || args[1] !== 'logout') return { ok: false };
      logouts++;
      // A native profile switch after the guard must not retarget the CLI logout.
      config.currentApp = 'other';
      const selector = args.indexOf('--profile');
      const app = config.apps.find((item) => item.name === (selector < 0 ? config.currentApp : args[selector + 1]));
      assert.ok(app);
      app.users = [];
      await writeFile(path, JSON.stringify(config));
      return { ok: true, value: { loggedOut: true } };
    },
    login: () => { throw new Error('unexpected login'); },
  });
  t.after(stop);
  const logout = server.handlers.get('lark/logout'); assert.ok(logout);
  await assert.rejects(logout(params, 1), /lark-native-application-mismatch/);
  assert.equal(logouts, 0);
  assert.deepEqual(JSON.parse(await readFile(path, 'utf8')), original);
  config.currentApp = params.configId;
  await writeFile(path, JSON.stringify(config));
  const out: unknown = await logout(params, 2);
  assert.ok(record(out)); assert.equal(out.logout, 'completed');
  const saved = JSON.parse(await readFile(path, 'utf8'));
  assert.deepEqual(saved.apps[0].users, []);
  assert.deepEqual(saved.apps[1].users, original.apps[1].users);
});
