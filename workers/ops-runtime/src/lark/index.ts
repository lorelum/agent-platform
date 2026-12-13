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
  read: (path: string) => Promise<string>;
  run: (args: string[], revision?: string) => Promise<CommandResult>;
  login: (args: string[], revision?: string) => ChildProcess;
  loginTimeoutMs?: number;
};
function environment(revision?: string): NodeJS.ProcessEnv {
  return { PATH: process.env.PATH, HOME: '/root', LANG: 'C.UTF-8', PLATFORM_LARK_EXPECTED_REVISION: revision };
}
function killLogin(child: ChildProcess): void {
  if (process.platform !== 'win32' && child.pid) {
    try { process.kill(-child.pid, 'SIGKILL'); return; } catch { /* injected child or already closed */ }
  }
  child.kill('SIGKILL');
}
const defaults: LarkDeps = {
  read: (path) => readFile(path, 'utf8'),
  run: async (args, revision) => {
    try {
      const { stdout } = await execute('/usr/local/bin/lark-cli', args, { env: environment(revision), timeout: 30_000, maxBuffer: 256 * 1024, encoding: 'utf8' });
      return { ok: true, value: JSON.parse(stdout) };
    } catch { return { ok: false }; }
  },
  login: (args, revision) => spawn('/usr/local/bin/lark-cli', args, { env: environment(revision), detached: true, stdio: ['ignore', 'pipe', 'ignore'] }),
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
  async function projection() {
    try {
      const value: unknown = JSON.parse(await deps.read('/etc/platform-lark/..data/selection.json'));
      if (!record(value) || typeof value.configId !== 'string' || typeof value.appId !== 'string' || typeof value.brand !== 'string' || typeof value.revision !== 'string' || !/^[0-9a-f]{64}$/.test(value.revision)) return;
      if (value.configId === '' && value.appId === '' && value.brand === '') return value;
      if (!/^lark-[0-9a-f]{12}$/.test(value.configId) || !/^cli_[A-Za-z0-9]+$/.test(value.appId) || !['feishu', 'lark'].includes(value.brand)) return;
      return value;
    } catch { return; }
  }
  async function inspect(params: Record<string, unknown>) {
    const projected = await projection();
    const result = { ready: false, user: identity(undefined), busy: Boolean(pending), supported: Boolean(projected), delivery: 'unknown', adoption: 'unknown', revision: projected ? String(projected.revision) : undefined };
    if (!projected) return result;
    if (params.configId !== projected.configId || params.appId !== projected.appId || params.revision !== projected.revision) return result;
    result.delivery = 'succeeded';
    if (!projected.configId) { result.user = identity({ status: 'not_configured' }); return result; }
    const native = await deps.run(['auth', 'status', '--json'], String(projected.revision));
    if (!native.ok || !record(native.value) || native.value.appId !== params.appId || native.value.defaultAs !== 'bot' || !record(native.value.identities)) { result.adoption = 'failed'; return result; }
    result.user = identity(native.value.identities.user);
    result.ready = true; result.adoption = 'succeeded';
    return result;
  }
  server.on('lark/status', (params) => withNativeWriter(server, () => inspect(params)));
  server.on('lark/login', async (params) => {
    if (typeof params.configId !== 'string' || !params.configId || typeof params.revision !== 'string' || typeof params.attemptId !== 'string' || !/^[0-9a-f-]{36}$/.test(params.attemptId)) throw new Error('invalid-lark-login');
    const attemptId = params.attemptId;
    const scopes = scopeList(params.scopes);
    const existing = attempts.get(params.attemptId);
    if (existing) {
      if (JSON.stringify(existing.scopes) !== JSON.stringify(scopes)) throw new Error('lark-attempt-input-changed');
      return existing;
    }
    if (pending) throw new Error('lark-login-busy');
    return withNativeWriter(server, async () => {
      if (pending) throw new Error('lark-login-busy');
      const status = await inspect(params);
      if (!status.ready) throw new Error('lark-application-not-ready');
      const attempt: Attempt = { id: attemptId, scopes, state: 'starting' };
      attempts.set(attempt.id, attempt);
      const child = deps.login(['auth', 'login', '--json', '--scope', scopes.join(' ')], String(params.revision));
      const { promise: done, resolve: resolveDone } = Promise.withResolvers<void>();
      const operation = { attempt, child, done, cancel: false };
      pending = operation;
      let started = Boolean(child.pid);
      let startFailed = false;
      let expired = false;
      child.once('spawn', () => { started = true; });
      const timer = setTimeout(() => { expired = true; operation.cancel = true; killLogin(child); }, deps.loginTimeoutMs ?? 15 * 60_000);
      if (child.stdout) {
        const lines = createInterface({ input: child.stdout });
        lines.on('line', (line) => {
          started = true;
          if (line.length > 64 * 1024) { killLogin(child); return; }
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
      child.on('error', () => {
        if (!started) startFailed = true;
      });
      child.once('close', () => {
        clearTimeout(timer);
        if (attempt.state !== 'succeeded' && attempt.state !== 'partial') {
          if (startFailed && !started) {
            attempt.state = 'unconfirmed';
            attempt.reason = 'native-login-start-failed';
          } else if (operation.cancel) {
            attempt.state = expired ? 'expired' : 'cancelled';
            attempt.reason = 'interrupted-write-unconfirmed';
          } else {
            attempt.state = 'unconfirmed';
            attempt.reason = 'native-login-unconfirmed';
          }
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
    if (operation?.attempt === attempt) { operation.cancel = true; killLogin(operation.child); await operation.done; }
    return { ...attempt, native: await inspect(params) };
  });
  server.on('lark/logout', async (params) => {
    if (typeof params.configId !== 'string' || !params.configId || typeof params.revision !== 'string') throw new Error('lark-application-not-projected');
    if (pending) throw new Error('lark-login-busy');
    return withNativeWriter(server, async () => {
      if (pending) throw new Error('lark-login-busy');
      if (!(await inspect(params)).ready) throw new Error('lark-native-application-mismatch');
      const out = await deps.run(['auth', 'logout', '--json', '--profile', String(params.configId)], String(params.revision));
      return { ...await inspect(params), logout: out.ok ? 'completed' : 'unconfirmed' };
    });
  });
  return async () => {
    const operation = pending;
    if (operation) { operation.cancel = true; killLogin(operation.child); await operation.done; }
  };
}
