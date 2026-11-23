import { spawnSync } from 'node:child_process';

export function run(command: string, args: string[], cwd: string, options: { env?: NodeJS.ProcessEnv; input?: string; allow?: number[] } = {}) {
  const child = spawnSync(command, args, {
    cwd, input: options.input, encoding: 'utf8', timeout: 30_000, maxBuffer: 4 * 1024 * 1024,
    env: { ...process.env, GIT_TERMINAL_PROMPT: '0', ...options.env }, windowsHide: true,
  });
  if (child.status === null || ![0, ...(options.allow ?? [])].includes(child.status)) {
    // Credential helpers and subprocess stderr are outside the tool disclosure boundary.
    const stderr = child.stderr ?? '';
    const category = /HTTP 401\b|authentication failed|could not read Username|not logged into/i.test(stderr) ? 'authentication required'
      : /HTTP 403\b|permission denied|access denied/i.test(stderr) ? 'permission denied'
      : /HTTP 404\b|bad object|not a valid object|couldn.t find remote ref|repository not found/i.test(stderr) ? 'repository, ref or object unavailable'
      : /failed to push some refs|\[remote rejected\]|\[rejected\]/i.test(stderr) ? 'remote rejected update'
      : /could not resolve host|failed to connect|connection timed out/i.test(stderr) ? 'remote connection failed' : undefined;
    const status = child.error?.code ?? (child.status !== null ? `exit ${child.status}` : child.signal ?? 'process error');
    throw new Error(`${command} ${args[0]}: ${status}${category ? ` (${category})` : ''}`);
  }
  return child.stdout;
}

export function gh<T>(cwd: string, endpoint: string, input?: object, method = 'POST'): T {
  return JSON.parse(run('gh', ['api', endpoint, ...(input ? ['--method', method, '--input', '-'] : [])], cwd,
    { input: input && JSON.stringify(input) }));
}

export function pages<T>(cwd: string, endpoint: string): T[] {
  const separator = endpoint.includes('?') ? '&' : '?';
  return JSON.parse(run('gh', ['api', '--paginate', '--slurp', `${endpoint}${separator}per_page=100`], cwd)).flat();
}

export const oid = /^[a-f0-9]{40}$/;
export const repoName = /^[A-Za-z0-9][A-Za-z0-9-]*\/[A-Za-z0-9_.-]+$/;
export const resourceName = /^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$/;
