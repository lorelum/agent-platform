/** Worker IPC diagnostics and Codex catalog operations; interaction belongs to Paseo. */

import { readFileSync } from 'node:fs';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { registerReloadCatalog } from './handlers/reload-catalog.js';
import { registerStatusHandlers } from './handlers/status.js';
import { IpcServer } from './ipc/index.js';

const execFileAsync = promisify(execFile);

const VERSION = '0.1.0';
const DEFAULT_TCP_PORT = 4600;

function parseArgs(): { transport: 'stdio' | 'tcp'; port: number } {
  const argv = process.argv.slice(2);
  let transport: 'stdio' | 'tcp' = 'stdio';
  let port = DEFAULT_TCP_PORT;
  const tIdx = argv.indexOf('--transport');
  if (tIdx >= 0) {
    const v = argv[tIdx + 1];
    if (v === 'stdio' || v === 'tcp') {
      transport = v;
    } else {
      process.stderr.write(`[runtime] 非法 --transport ${v}（stdio|tcp）\n`);
      process.exit(1);
    }
  }
  const pIdx = argv.indexOf('--port');
  if (pIdx >= 0) {
    const n = Number(argv[pIdx + 1]);
    if (!Number.isInteger(n) || n <= 0 || n > 65535) {
      process.stderr.write(`[runtime] 非法 --port ${argv[pIdx + 1]}\n`);
      process.exit(1);
    }
    port = n;
  }
  return { transport, port };
}

const { transport, port } = parseArgs();
const server = new IpcServer(VERSION);

server.on('ping', async () => ({ pong: true, version: VERSION }));
registerStatusHandlers(server);

if (transport === 'stdio') {
  server.attachStdio();
  // stdio 启动事件（TCP 模式不发——hello-ok 即注册，ADR 0005）
  server.emit('runtime.ready', { version: VERSION });
  await server.waitStdioClosed();
  process.exit(0);
}

// —— tcp 形态 ——
// IPC token：Secret 目录投影文件，每次 hello 重读（轮换经重读收敛，ADR 0005）
const tokenFile = process.env.IPC_TOKEN_FILE;
if (!tokenFile) {
  process.stderr.write('[runtime] tcp 形态必须设置 IPC_TOKEN_FILE（fail-closed）\n');
  process.exit(1);
}
server.requireAuth = true;
server.tokenProvider = () => {
  try {
    return readFileSync(tokenFile);
  } catch {
    return null; // 读失败 = 拒绝（fail-closed，不降级）
  }
};
// Operations remain local to this Pod; failures never request a resource restart.
const catalogFile = '/etc/codex-config/model-catalog.json';
registerReloadCatalog(server, {
  readCatalog: () => readFileSync(catalogFile),
  restartPaseo: async () => {
    await execFileAsync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'restart', 'paseo-daemon'], { timeout: 30_000 });
  },
  listModels: async () => {
    const { stdout } = await execFileAsync('paseo', ['provider', 'models', 'codex', '--json', '--host', '127.0.0.1:6767'], { timeout: 15_000, maxBuffer: 1024 * 1024 });
    const models: unknown = JSON.parse(stdout);
    return models;
  },
  sleep: (ms) => new Promise<void>((resolve) => { setTimeout(resolve, ms).unref(); }),
  hashWaitMs: 120_000,
  confirmWaitMs: 90_000,
  pollIntervalMs: 2_000,
});
const boundPort = await server.listen(port);
process.stderr.write(`[runtime] ipc listening on :${boundPort}（instance ${server.info.runtimeInstanceId}）\n`);
await server.runUntilClosed();
process.exit(0);
