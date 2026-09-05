/**
 * agent-runtime 入口（TS 会话面）
 *
 * 被 Go 编排面 spawn，经 NDJSON stdio IPC 通信（ipc/ipc.schema.json）。
 * 启动即发 runtime.ready；注册 ping（健康）+ session 控制（start/steer/interrupt）。
 * codex 经 AppServerClient（常驻 codex app-server）跑——一个 app-server 多 thread。
 */

import { IpcServer } from './ipc/index.js';
import { AppServerClient } from './codex/appserver.js';
import { CodexSession, type SessionStartParams } from './codex/session.js';

const VERSION = '0.1.0';

const server = new IpcServer();
const appServer = new AppServerClient(); // 常驻 codex app-server（stdio://）

// 会话注册表：sessionId → CodexSession（跟踪 thread，供 steer/interrupt）
const sessions = new Map<string, CodexSession>();

// ping：健康检查
server.on('ping', async () => ({ pong: true, version: VERSION }));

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

// 启动完成 → 通知 Go
server.emit('runtime.ready', { version: VERSION });

// 阻塞读 stdin；stdin 关闭（Go 退出）则本进程退出
await server.start();
appServer.stop();
process.exit(0);
