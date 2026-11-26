import { spawn } from 'node:child_process';
import { mkdir, writeFile } from 'node:fs/promises';
import { homedir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const plugin = dirname(fileURLToPath(import.meta.url));
const home = resolve(process.argv[2] ?? join(homedir(), '.ap-omp'));
const daemonHome = join(home, 'paseo');
const nativeDir = resolve(process.env.AP_OMP_NATIVE_DIR ?? join(homedir(), '.omp', 'agent'));
const port = process.env.AP_OMP_PORT ?? '47671';
if (!/^\d+$/.test(port) || Number(port) < 1024 || Number(port) > 65535) {
  throw new Error('AP_OMP_PORT must be an unprivileged TCP port');
}
await mkdir(daemonHome, { recursive: true });
await mkdir(join(home, 'agents'), { recursive: true });
const config = {
  version: 1,
  daemon: { listen: `127.0.0.1:${port}`, relay: { enabled: false } },
  pluginsEnabled: true,
  plugins: { 'ap-omp': { source: 'directory', path: plugin, enabled: true } },
};
try {
  await writeFile(join(daemonHome, 'config.json'), JSON.stringify(config, null, 2) + '\n', { flag: 'wx', mode: 0o600 });
} catch (error) {
  if (error?.code !== 'EEXIST') throw error;
}
const main = join(plugin, 'node_modules', '@getpaseo', 'server', 'dist', 'scripts', 'supervisor-entrypoint.js');
const daemon = spawn(process.execPath, [main, '--no-relay', '--no-inject-mcp', '--no-web-ui'], {
  stdio: 'inherit',
  env: { ...process.env, PASEO_HOME: daemonHome, PASEO_LISTEN: `127.0.0.1:${port}`,
    AP_OMP_HOME: home, AP_OMP_PLUGIN: plugin, AP_OMP_NATIVE_DIR: nativeDir },
});
for (const signal of ['SIGINT', 'SIGTERM']) process.on(signal, () => daemon.kill(signal));
daemon.once('exit', (code) => { process.exitCode = code ?? 1; });
daemon.once('error', (error) => { console.error(error.message); process.exitCode = 1; });
