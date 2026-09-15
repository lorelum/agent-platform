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
import { AppServerClient } from './codex/appserver.js';
import { AppServerWsClient } from './codex/appserver-ws.js';
import { reconcileActiveTurns } from './codex/reconcile.js';
import { CodexSession, type SessionStartParams } from './codex/session.js';
import { registerStatusHandlers } from './handlers/status.js';
import { registerThreadsHandlers } from './handlers/threads.js';
import { IpcServer } from './ipc/index.js';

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

// 会话注册表：sessionId → CodexSession（跟踪 thread，供 steer/interrupt）
const sessions = new Map<string, CodexSession>();

// ping：健康检查
server.on('ping', async () => ({ pong: true, version: VERSION }));

// 状态方法（#88）：session/status 三态 + agent/status（可测的独立模块）
registerStatusHandlers(server, { appServer, sessions });

// 会话列表（#114）：session/list 透传 app-server thread/list（rollout 全量，
// 覆盖手机通道会话），最小投影 + 分页游标
registerThreadsHandlers(server, { appServer });

// 断连对账（#126）：app-server ws 断开期间通知不重放、崩溃则 turn 随进程
// 死亡——重连后对在飞会话经 thread/list 对账，终结者收敛为 session.error
// （CP 侧 CloseSession(failed)），防会话行与 idle 评估双搁浅（#122 发现 1）。
// 日志走 stderr（IPC 纪律：stdout 是帧通道）。
appServer.onReconnected(() => {
  void reconcileActiveTurns(
    appServer,
    sessions,
    (sessionId, reason) => {
      sessions.delete(sessionId);
      server.emit('session.error', { sessionId, error: { message: reason } });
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
      onError: (err) => {
        sessions.delete(sessionId);
        server.emit('session.error', { sessionId, error: { message: err.message } });
      },
    },
  );

  // 立即返回 sessionId（会话异步跑，事件流回）
  return { sessionId };
});

// session/steer：中途插话（进行中 turn）
server.on('session/steer', async (params) => {
  const p = params as { sessionId?: string; input?: string };
  const session = p.sessionId ? sessions.get(p.sessionId) : undefined;
  if (!session) throw new Error(`session ${p.sessionId} 不存在或已结束`);
  await session.steer(p.input ?? '');
  return { ok: true };
});

// session/interrupt：打断当前 turn
server.on('session/interrupt', async (params) => {
  const p = params as { sessionId?: string };
  const session = p.sessionId ? sessions.get(p.sessionId) : undefined;
  if (!session) throw new Error(`session ${p.sessionId} 不存在或已结束`);
  await session.interrupt();
  return { ok: true };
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
const boundPort = await server.listen(port);
process.stderr.write(`[runtime] ipc listening on :${boundPort}（instance ${server.info.runtimeInstanceId}）\n`);
await server.runUntilClosed();
process.exit(0);
