/** Worker IPC entrypoint: stdio diagnostics; TCP observes the resident Codex WS connection. */

import { readFileSync } from 'node:fs';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { AppServerWsClient } from './codex/appserver-ws.js';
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

// stdio has no Codex dependency; only TCP observes the resident app-server.
const appServer = transport === 'tcp' ? new AppServerWsClient() : null;
server.on('ping', async () => ({ pong: true, version: VERSION }));
registerStatusHandlers(server, { appServer });

if (transport === 'stdio') {
  server.attachStdio();
  // stdio 启动事件（TCP 模式不发——hello-ok 即注册，ADR 0005）
  server.emit('runtime.ready', { version: VERSION });
  await server.waitStdioClosed();
  process.exit(0);
}

// —— tcp 形态 ——
if (appServer === null) throw new Error('tcp requires WS observer');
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
// catalog 热载（#174）：仅 tcp 部署态注册（stdio 开发态无 supervisord——CP
// 侧调用得 -32601 methodNotFound，落全量 pod 重建兜底）。时间预算与 CP 侧
// reloadTimeout 呼应：hash 120s + supervisorctl 30s + 重连 90s。
// 重连预算 90s 的两次 live 假失败教训（v2.11 45s / v2.12 90s 同结局）：
// 真因是懒连接——空闲容器 ws 从未首连，connected 恒 false，判据空转烧完
// 预算→误判退回全量重建（app-server 重启实际已成功）。修复 = 下方 warmup
// 预热建连；90s 只作为真实重连场景的余量（退避 base 1s 翻倍 cap 30s +
// stopwaitsecs 3s×2）。
const catalogFile = '/etc/codex-config/model-catalog.json';
registerReloadCatalog(server, {
  appServer,
  catalogFile,
  supervisorConfig: '/etc/supervisor/supervisord.conf',
  supervisorctl: async (args) => {
    try {
      const { stdout, stderr } = await execFileAsync('supervisorctl', args, { timeout: 30_000 });
      // 输出只回 stderr（IPC 纪律：stdout 是帧通道）
      if (stdout.trim()) process.stderr.write(`[reload-catalog] supervisorctl: ${stdout.trim()}\n`);
      if (stderr.trim()) process.stderr.write(`[reload-catalog] supervisorctl stderr: ${stderr.trim()}\n`);
    } catch (err) {
      throw new Error(`supervisorctl ${args.join(' ')} 失败: ${err instanceof Error ? err.message : String(err)}`);
    }
  },
  readCatalog: () => readFileSync(catalogFile),
  sleep: (ms) => new Promise<void>((resolve) => {
    setTimeout(resolve, ms).unref();
  }),
  hashWaitMs: 120_000,
  reconnectWaitMs: 90_000,
  pollIntervalMs: 2_000,
});
const boundPort = await server.listen(port);
// 预热建连（#174 v2.12 live 教训，tcp 形态）：懒连接让空闲容器的
// agent/status 谎报 disconnected、reload-catalog 生效判据恒 false（见上）。
// 启动即拨号，open() 无限退避容忍 app-server 的启动窗口。
appServer.warmup();
process.stderr.write(`[runtime] ipc listening on :${boundPort}（instance ${server.info.runtimeInstanceId}）\n`);
await server.runUntilClosed();
appServer.stop();
process.exit(0);
