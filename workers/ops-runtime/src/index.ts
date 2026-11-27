/** Worker IPC diagnostics and native configuration operations; interaction belongs to Paseo. */

import { readFileSync } from 'node:fs';
import { registerStatusHandlers } from './handlers/status.js';
import { IpcServer } from './ipc/index.js';
import { registerPaseoLink } from './paseo/link.js';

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
// Native operations are TCP-only; stdio diagnostics do not need their dependency graph.
const { registerCodexOperations } = await import('./agents/codex/index.js');
const { registerOmpOperations } = await import('./agents/omp/index.js');
const { registerSkillsOperations } = await import('./skills/index.js');
const { registerInstructionsOperations } = await import('./instructions/index.js');
const { registerMCPOperations } = await import('./mcp/index.js');
const { registerPluginOperations } = await import('./plugins/index.js');
const { registerLarkOperations } = await import('./lark/index.js');
registerCodexOperations(server);
registerOmpOperations(server);
registerSkillsOperations(server);
registerInstructionsOperations(server);
registerMCPOperations(server);
registerPluginOperations(server);
const stopLark = registerLarkOperations(server);
if (process.env.PASEO_LINK_VERSION === 'central-v1') {
  registerPaseoLink(server);
}
const boundPort = await server.listen(port);
process.stderr.write(`[runtime] ipc listening on :${boundPort}（instance ${server.info.runtimeInstanceId}）\n`);
await server.runUntilClosed();
await stopLark();
process.exit(0);
