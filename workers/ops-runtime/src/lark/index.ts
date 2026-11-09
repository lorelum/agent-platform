import { spawn, execFile, type ChildProcess } from 'node:child_process';
import { readFile } from 'node:fs/promises';
import { createInterface } from 'node:readline';
import { promisify } from 'node:util';
import type { IpcServer } from '../ipc/index.js';
import { withNativeWriter } from '../native-writer.js';

const execute = promisify(execFile);
function record(v: unknown): v is Record<string, unknown> { return typeof v === 'object' && v !== null && !Array.isArray(v); }
const states: Record<string, true> = { ready: true, not_configured: true, missing: true, needs_refresh: true, verify_failed: true, error: true };
function identity(v: unknown) {
  if (!record(v)) return { status: 'unknown' };
  return {
    status: typeof v.status === 'string' && Object.hasOwn(states, v.status) ? v.status : 'unknown',
    openId: typeof v.openId === 'string' ? v.openId : undefined,
    userName: typeof v.userName === 'string' ? v.userName : undefined,
    scope: typeof v.scope === 'string' ? v.scope : undefined,
  };
}
type CommandResult = { ok: boolean; value?: unknown };
export type LarkDeps = {
  env: NodeJS.ProcessEnv;
  read: (path: string) => Promise<string>;
  run: (args: string[]) => Promise<CommandResult>;
  login: (args: string[]) => ChildProcess;
};
function environment(): NodeJS.ProcessEnv {
  return { PATH: process.env.PATH, HOME: '/root', LANG: 'C.UTF-8', LARKSUITE_CLI_NO_UPDATE_NOTIFIER: '1', LARKSUITE_CLI_NO_SKILLS_NOTIFIER: '1', LARKSUITE_CLI_CONFIG_DIR: process.env.LARKSUITE_CLI_CONFIG_DIR, LARKSUITE_CLI_DATA_DIR: process.env.LARKSUITE_CLI_DATA_DIR };
}
const defaults: LarkDeps = {
  env: process.env,
  read: (path) => readFile(path, 'utf8'),
  run: async (args) => {
    try {
      const { stdout } = await execute('/usr/local/bin/lark-cli', args, { env: environment(), timeout: 30_000, maxBuffer: 256 * 1024, encoding: 'utf8' });
      return { ok: true, value: JSON.parse(stdout) };
    } catch { return { ok: false }; }
  },
  login: (args) => spawn('/usr/local/bin/lark-cli', args, { env: environment(), stdio: ['ignore', 'pipe', 'ignore'] }),
};
type Attempt = {
  id: string; scopes: string[]; state: string; verificationUri?: string; userCode?: string; expiresAt?: string;
  granted?: string[]; missing?: string[]; refreshTokenIssued?: boolean; reason?: string;
};
function strings(v: unknown): string[] | undefined { return Array.isArray(v) && v.every((item) => typeof item === 'string') ? v : undefined; }
function scopeList(value: unknown): string[] {
  const scopes = strings(value);
  if (!scopes?.length || scopes.length > 100 || scopes.some((scope) => !/^[A-Za-z0-9_.:-]{1,160}$/.test(scope))) throw new Error('invalid-lark-scopes');
  return [...new Set(scopes)];
}
function authorizationURL(v: unknown): string | undefined {
  if (typeof v !== 'string' || v.length > 4096) return;
  try { const url = new URL(v); if (url.protocol === 'https:' && ['accounts.feishu.cn', 'accounts.larksuite.com'].includes(url.hostname) && !url.username && !url.password) return v; } catch { /* no public URL */ }
}
export function registerLarkOperations(server: IpcServer, deps: LarkDeps = defaults): () => Promise<void> {
  const attempts = new Map<string, Attempt>();
  let pending: { attempt: Attempt; child: ChildProcess; done: Promise<void>; cancel: boolean } | undefined;
  function selected(params: Record<string, unknown>): boolean {
    return typeof params.configId === 'string' && params.configId !== '' && params.configId === deps.env.PLATFORM_LARK_CONFIG_ID && params.appId === deps.env.PLATFORM_LARK_APP_ID;
  }
  async function inspect(params: Record<string, unknown>) {
    const result = { ready: false, user: identity(undefined), busy: Boolean(pending) };
    if (!selected(params)) return result;
    try {
      const config: unknown = JSON.parse(await deps.read(`${deps.env.LARKSUITE_CLI_CONFIG_DIR}/config.json`));
      if (!record(config) || !Array.isArray(config.apps) || config.apps.length !== 1 || config.currentApp !== params.configId) return result;
      const app: unknown = config.apps[0];
      if (!record(app) || app.appId !== params.appId || app.defaultAs !== 'bot' || !record(app.appSecret) || app.appSecret.source !== 'file' || app.appSecret.id !== '/etc/platform-lark/app-secret') return result;
      const native = await deps.run(['auth', 'status', '--json']);
      if (!native.ok || !record(native.value) || native.value.appId !== params.appId || native.value.defaultAs !== 'bot' || !record(native.value.identities)) return result;
      result.user = identity(native.value.identities.user);
      result.ready = true;
    } catch { /* Native state is unconfirmed; never infer that no credentials exist. */ }
    return result;
  }
  server.on('lark/status', (params) => inspect(params));
  server.on('lark/login', async (params) => {
    if (!selected(params) || typeof params.attemptId !== 'string' || !/^[0-9a-f-]{36}$/.test(params.attemptId)) throw new Error('invalid-lark-login');
    const attemptId = params.attemptId;
    const scopes = scopeList(params.scopes);
    const existing = attempts.get(params.attemptId);
    if (existing) {
      if (JSON.stringify(existing.scopes) !== JSON.stringify(scopes)) throw new Error('lark-attempt-input-changed');
      return existing;
    }
    if (pending) throw new Error('lark-login-busy');
    return withNativeWriter(server, async () => {
      const status = await inspect(params);
      if (!status.ready) throw new Error('lark-application-not-ready');
      const attempt: Attempt = { id: attemptId, scopes, state: 'starting' };
      attempts.set(attempt.id, attempt);
      const child = deps.login(['auth', 'login', '--json', '--scope', scopes.join(' ')]);
      const { promise: done, resolve: resolveDone } = Promise.withResolvers<void>();
      const operation = { attempt, child, done, cancel: false };
      pending = operation;
      const timer = setTimeout(() => { attempt.reason = 'native-login-expired'; operation.cancel = true; child.kill('SIGKILL'); }, 15 * 60_000);
      if (child.stdout) {
        const lines = createInterface({ input: child.stdout });
        lines.on('line', (line) => {
          if (line.length > 64 * 1024) { child.kill('SIGKILL'); return; }
          let value: unknown; try { value = JSON.parse(line); } catch { return; }
          if (!record(value)) return;
          if (value.event === 'device_authorization') {
            attempt.state = 'waiting';
            attempt.verificationUri = authorizationURL(value.verification_uri_complete) ?? authorizationURL(value.verification_uri);
            if (typeof value.user_code === 'string' && /^[A-Za-z0-9-]{1,64}$/.test(value.user_code)) attempt.userCode = value.user_code;
            if (typeof value.expires_in === 'number' && value.expires_in > 0 && value.expires_in <= 3600) attempt.expiresAt = new Date(Date.now() + value.expires_in * 1000).toISOString();
          } else if (value.event === 'authorization_complete') {
            attempt.granted = strings(value.granted); attempt.missing = strings(value.missing);
            attempt.refreshTokenIssued = value.refresh_token_issued === true;
            attempt.state = attempt.missing?.length ? 'partial' : 'succeeded';
          }
        });
      }
      child.on('error', () => { attempt.reason = 'native-login-start-failed'; });
      child.once('close', () => {
        clearTimeout(timer);
        if (attempt.state !== 'succeeded' && attempt.state !== 'partial') {
          attempt.state = operation.cancel ? attempt.reason === 'native-login-expired' ? 'expired' : 'cancelled' : 'unconfirmed';
          attempt.reason = operation.cancel ? 'interrupted-write-unconfirmed' : 'native-login-unconfirmed';
        }
        // Cancellation does not logout or claim that an interrupted write did not commit.
        pending = undefined; resolveDone();
      });
      return attempt;
    });
  });
  server.on('lark/authorization', async (params) => {
    const attempt = typeof params.attemptId === 'string' ? attempts.get(params.attemptId) : undefined;
    if (!attempt) return { state: 'unknown', reason: 'attempt-not-in-this-runtime' };
    return { ...attempt, native: pending?.attempt === attempt ? undefined : await inspect(params) };
  });
  server.on('lark/cancel', async (params) => {
    const attempt = typeof params.attemptId === 'string' ? attempts.get(params.attemptId) : undefined;
    if (!attempt) return { state: 'unknown', reason: 'attempt-not-in-this-runtime', native: await inspect(params) };
    const operation = pending;
    if (operation?.attempt === attempt) { operation.cancel = true; operation.child.kill('SIGKILL'); await operation.done; }
    return { ...attempt, native: await inspect(params) };
  });
  server.on('lark/logout', async (params) => {
    if (!selected(params)) throw new Error('lark-application-not-projected');
    if (pending) throw new Error('lark-login-busy');
    return withNativeWriter(server, async () => {
      const config: unknown = JSON.parse(await deps.read(`${deps.env.LARKSUITE_CLI_CONFIG_DIR}/config.json`));
      if (!record(config) || config.currentApp !== params.configId || !Array.isArray(config.apps)) throw new Error('lark-native-application-mismatch');
      const app: unknown = config.apps.find((item: unknown) => record(item) && item.name === params.configId);
      if (!record(app) || typeof app.name !== 'string' || app.appId !== params.appId) throw new Error('lark-native-application-mismatch');
      const out = await deps.run(['auth', 'logout', '--json', '--profile', app.name]);
      return { ...await inspect(params), logout: out.ok ? 'completed' : 'unconfirmed' };
    });
  });
  return async () => {
    const operation = pending;
    if (operation) { operation.cancel = true; operation.child.kill('SIGKILL'); await operation.done; }
  };
}
