/**
 * agent-runtime 入口（TS 会话面）
 *
 * 双传输（ADR 0005）：stdio（开发态，Go 编排面本地 spawn）；tcp（部署态，
 * worker 内常驻监听 :4600，hello 鉴权后单活跃连接）。stdio：启动即发
 * runtime.ready；tcp：不发——hello-ok 即注册。
 * codex 经 AppServerClient（stdio 形态）。tcp 形态不 spawn app-server——
 * 部署态须复用 worker 常驻实例（ws :4500，ADR 0002），ws 客户端随部署
 * 收口批次接入；接入前 session 方法显式失败（fail-closed，不降级）。
 */

import { readFileSync } from 'node:fs';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { AppServerClient } from './codex/appserver.js';
import { AppServerWsClient } from './codex/appserver-ws.js';
import { reconcileActiveTurns } from './codex/reconcile.js';
import { sessionErrorPayload } from './codex/errors.js';
import { CodexSession, type SessionStartParams } from './codex/session.js';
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

// app-server 客户端（#92 传输改造）：stdio（dev）= 本地 spawn；tcp（worker 内）
// = ws 客户端连常驻 app-server（ws://127.0.0.1:4500 + Bearer /run/codex-ws-token，
// ADR 0002 选项 A——与电脑端同 token 同路径，断线退避重连）
const appServer = transport === 'stdio' ? new AppServerClient() : new AppServerWsClient();

// 会话注册表：sessionId → CodexSession（跟踪 thread，供状态与对账）
const sessions = new Map<string, CodexSession>();

// ping：健康检查
server.on('ping', async () => ({ pong: true, version: VERSION }));

// 状态方法（#88）：agent/status（idle 评估器的活动源，可测的独立模块）
registerStatusHandlers(server, { appServer, sessions });

// 断连对账（#126）：app-server ws 断开期间通知不重放、崩溃则 turn 随进程
// 死亡——重连后对在飞会话经 thread/list 对账，终结者收敛为 session.error
// （CP 侧 CloseSession(failed)），防会话行与 idle 评估双搁浅（#122 发现 1）。
// error.code=unknown（#187 期1）：turn 终态在断连黑洞里，可能已计费/已触发
// 工具副作用，勿归 terminal。日志走 stderr（IPC 纪律：stdout 是帧通道）。
appServer.onReconnected(() => {
  void reconcileActiveTurns(
    appServer,
    sessions,
    (sessionId, reason) => {
      sessions.delete(sessionId);
      server.emit('session.error', { sessionId, error: sessionErrorPayload('reconcile', reason) });
    },
    (msg) => process.stderr.write(`[reconcile] ${msg}\n`),
  ).then(
    (n) => {
      if (n > 0) process.stderr.write(`[reconcile] 断连对账收敛 ${n} 个会话\n`);
    },
    (err) => {
      process.stderr.write(`[reconcile] 对账异常：${err instanceof Error ? err.message : String(err)}\n`);
    },
  );
});

// session/start：起 codex 会话（thread），事件经 IPC 流回 Go
server.on('session/start', async (params) => {
  const p = params as unknown as SessionStartParams & { sessionId?: string };
  const sessionId = p.sessionId ?? `sess-${Date.now()}`;
  const session = new CodexSession(appServer);
  sessions.set(sessionId, session);

  // 事件 → IPC 通知（Go 编排面消费）
  void session.start(
    { cwd: p.cwd, model: p.model, input: p.input },
    {
      onStarted: (threadId) => server.emit('session.started', { sessionId, threadId }),
      onDelta: (delta) => server.emit('item.delta', { sessionId, delta }),
      onEnded: (info) => {
        sessions.delete(sessionId);
        server.emit('session.ended', { sessionId, status: 'completed', usage: info.usage });
      },
      onError: (err, source) => {
        sessions.delete(sessionId);
        // error.code 按来源分类（#187 期1）：turn=确定失败/网关码透传；
        // start=RPC 拒绝与传输失败不可分 → 结果未知
        server.emit('session.error', { sessionId, error: sessionErrorPayload(source, err.message) });
      },
    },
  );

  // 立即返回 sessionId（会话异步跑，事件流回）
  return { sessionId };
});

if (transport === 'stdio') {
  server.attachStdio();
  // stdio 启动事件（TCP 模式不发——hello-ok 即注册，ADR 0005）
  server.emit('runtime.ready', { version: VERSION });
  await server.waitStdioClosed();
  appServer?.stop();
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
if (appServer instanceof AppServerWsClient) appServer.warmup();
process.stderr.write(`[runtime] ipc listening on :${boundPort}（instance ${server.info.runtimeInstanceId}）\n`);
await server.runUntilClosed();
process.exit(0);
