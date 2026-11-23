import { spawnSync } from 'node:child_process';

export function run(command: string, args: string[], cwd: string, options: { env?: NodeJS.ProcessEnv; input?: string; allow?: number[] } = {}) {
  const child = spawnSync(command, args, {
    cwd, input: options.input, encoding: 'utf8', timeout: 30_000, maxBuffer: 4 * 1024 * 1024,
    env: { ...process.env, GIT_TERMINAL_PROMPT: '0', ...options.env }, windowsHide: true,
  });
  if (child.status === null || ![0, ...(options.allow ?? [])].includes(child.status)) {
    // Credential helpers and subprocess stderr are outside the tool disclosure boundary.
    throw new Error(`${command} ${args[0]}: ${child.error ? child.error.code ?? 'process error' : `exit ${child.status}`}`);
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
