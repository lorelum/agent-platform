/**
 * agent-runtime 入口（TS 会话面）
 *
 * 被 Go 编排面 spawn，经 NDJSON stdio IPC 通信（ipc/ipc.schema.json）。
 * 启动即发 runtime.ready；注册 ping（健康）+ session/start（起 codex 会话）。
 * codex 会话经 CodexSession（@openai/codex-sdk）跑，事件转 IPC 流回 Go。
 */

import { IpcServer } from './ipc/index.js';
import { CodexSession, type SessionStartParams } from './codex/session.js';

const VERSION = '0.1.0';

const server = new IpcServer();

// ping：健康检查
server.on('ping', async () => ({ pong: true, version: VERSION }));

// session/start：起 codex 会话，事件经 IPC 流回 Go
server.on('session/start', async (params) => {
  const p = params as unknown as SessionStartParams & { sessionId?: string };
  const sessionId = p.sessionId ?? `sess-${Date.now()}`;
  const session = new CodexSession();

  // 事件 → IPC 通知（Go 编排面消费）
  void session.start(
    { cwd: p.cwd, model: p.model, input: p.input },
    {
      onStarted: (threadId) => server.emit('session.started', { sessionId, threadId }),
      onDelta: (delta) => server.emit('item.delta', { sessionId, delta }),
      onEnded: (info) =>
        server.emit('session.ended', {
          sessionId,
          status: 'completed',
          usage: info.usage,
        }),
      onError: (err) => server.emit('session.error', { sessionId, error: { message: err.message } }),
    },
  );

  // 立即返回 sessionId（会话异步跑，事件流回）
  return { sessionId };
});

// 启动完成 → 通知 Go
server.emit('runtime.ready', { version: VERSION });

// 阻塞读 stdin；stdin 关闭（Go 退出）则本进程退出
await server.start();
process.exit(0);
