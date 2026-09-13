/**
 * IPC 状态方法（#88）：session/status 与 agent/status。
 *
 * 三态语义（issue #88）：
 * - session/status —— state: live｜unknown；currentTurn: 对象或 null。
 *   live + null = 已知无活跃 turn；unknown + null = 无法确认，消费方不得按
 *   「无活跃」处理（unknown ≠ 已知无）。
 * - agent/status —— activeTurnCount: 数值或 null（null = unknown，app-server
 *   断连时本进程 turn 计数不可信）；appServer: connected｜disconnected｜unknown
 *   （tcp 形态 ws 客户端未接入 → unknown）；connections = 已认证活跃连接数
 *   （单活跃策略下恒 0 或 1）。
 *
 * 响应不含任何凭据（红线：token/认证帧不进出状态面）。
 */

import type { IpcServer } from '../ipc/index.js';

/** CodexSession 的结构化依赖（测试可注入 fake，不经 as 逃逸）。 */
export type StatusSession = {
  currentTurn(): { turnId: string | null } | null;
  hasActiveTurn(): boolean;
};

/** AppServerClient 的结构化依赖（connected = 子进程存活）。 */
export type StatusAppServer = {
  readonly connected: boolean;
};

/** 注册状态方法处理器。 */
export function registerStatusHandlers(
  server: IpcServer,
  deps: { appServer: StatusAppServer | null; sessions: Map<string, StatusSession> },
): void {
  const { appServer, sessions } = deps;

  server.on('session/status', async (params) => {
    const p = params as { sessionId?: string };
    const session = p.sessionId !== undefined ? sessions.get(p.sessionId) : undefined;
    if (session === undefined) {
      // 不在册（未起过 / 已结束 / 本进程重启后丢失）→ 无法确认
      return { state: 'unknown', currentTurn: null };
    }
    return { state: 'live', currentTurn: session.currentTurn() };
  });

  server.on('agent/status', async () => {
    const appServerState: 'connected' | 'disconnected' | 'unknown' =
      appServer !== null ? (appServer.connected ? 'connected' : 'disconnected') : 'unknown';
    const activeTurnCount =
      appServerState === 'connected'
        ? [...sessions.values()].filter((s) => s.hasActiveTurn()).length
        : null;
    return { activeTurnCount, appServer: appServerState, connections: server.authenticatedConnections };
  });
}
