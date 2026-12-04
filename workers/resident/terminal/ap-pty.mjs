import { registerHooks } from 'node:module';
import { posix } from 'node:path';
import { spawn as spawnPty } from 'node-pty';

const workerURL = new URL('./terminal-worker.mjs', import.meta.url).href;
const shell = '/usr/local/bin/worker-terminal-shell';

// Interpose only the pinned terminal worker's PTY import. Keep its socket,
// replay, and lifecycle unchanged, but never spawn a caller-selected program.
registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === 'node-pty' && context.parentURL === workerURL) {
      return { url: import.meta.url, shortCircuit: true };
    }
    return nextResolve(specifier, context);
  },
});

export function spawn(command, args, { cwd, rows, cols, env }) {
  if (command !== shell || !Array.isArray(args) || args[0] !== cwd ||
      typeof cwd !== 'string' || cwd !== posix.normalize(cwd) ||
      (cwd !== '/workspace' && !cwd.startsWith('/workspace/'))) {
    throw new Error('Worker PTY requires the fixed workspace shell');
  }
  return spawnPty(shell, args, {
    cwd, rows, cols, name: 'xterm-256color',
    // The wrapper builds the sandbox env. Only node-pty's session id is needed
    // outside it for the upstream worker's process ownership check.
    env: { PASEO_TERMINAL_ID: env?.PASEO_TERMINAL_ID ?? '' },
  });
}
