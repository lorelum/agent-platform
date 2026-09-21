/**
 * codex 会话管理器（app-server 常驻版，替代 codex-sdk 串行版——#43）
 *
 * 一个 AppServerClient（常驻 codex app-server）服务多个 thread 会话。
 * 每个会话 = 一个 thread：thread/start → turn/start → 事件流（item 增量/
 * turn 完成）→ steer/interrupt 会话控制。
 *
 * 模型配置（D14 零密钥）：codex app-server 读 ~/.codex/config.toml
 * （base_url 走 llm-gateway 无 key）——本模块不持任何上游密钥。
 */

import type { AppServerBackend } from './appserver.js';

export type SessionStartParams = {
  cwd?: string;
  model?: string;
  input?: string;
};

export type SessionEvents = {
  onStarted: (threadId: string) => void;
  onDelta: (delta: string) => void;
  onEnded: (info: { usage?: unknown }) => void;
  /** source：turn=turn/failed 通知（确定失败）；start=thread/turn 启动异常
   * （RPC 拒绝与传输失败不可分，结果未知）——分类依据（#187 期1）。 */
  onError: (err: Error, source: 'turn' | 'start') => void;
};

/** 一个 codex 会话（一个 thread）。 */
export class CodexSession {
  private client: AppServerBackend;
  private threadId: string | null = null;
  private turnActive = false;

  constructor(client: AppServerBackend) {
    this.client = client;
  }

  /** 起 thread + 跑一轮（事件流经 client 通知回调转发）。 */
  async start(params: SessionStartParams, events: SessionEvents): Promise<void> {
    try {
      // thread/start
      const threadId = await this.client.startThread({
        cwd: params.cwd,
        model: params.model,
      });
      this.threadId = threadId;
      events.onStarted(threadId);

      // 订阅本 thread 的事件（流式增量 / turn 完成）
      // 增量正源 = item/agentMessage/delta（{threadId,itemId,delta} 纯文本增量）
      this.client.onNotification('item/agentMessage/delta', (p) => {
        const evt = p as { threadId: string; delta?: string };
        if (evt.threadId !== threadId) return;
        if (evt.delta) events.onDelta(evt.delta);
      });
      // turn 终结（成功与失败同一条通知）：codex 0.153.4 **不存在 turn/failed**
      // （二进制 0 处，live 双故障注入实证），失败 turn 也走 turn/completed，
      // 携带 turn.status="failed" + turn.error（协议生成 schema：Turn.error
      // 「Only populated when the Turn's status is failed」；TurnStatus 枚举
      // completed/interrupted/failed/inProgress）。live 后果（修前）：401/502
      // 失败一律记 session.ended(completed)——终态错 + session.error 零发射。
      // interrupted = 用户主动打断，不是失败，维持 ended 语义。
      this.client.onNotification('turn/completed', (p) => {
        const evt = p as {
          threadId: string;
          turn?: { status?: string; error?: { message?: string } | null };
        };
        if (evt.threadId !== threadId) return;
        this.turnActive = false;
        if (evt.turn?.status === 'failed') {
          events.onError(new Error(evt.turn.error?.message ?? 'turn failed'), 'turn');
          return;
        }
        events.onEnded({});
      });

      // turn/start（发消息，事件异步流回）
      this.turnActive = true;
      const input = params.input ? [{ type: 'text', text: params.input }] : [];
      await this.client.startTurn(threadId, input);
    } catch (err) {
      events.onError(err instanceof Error ? err : new Error(String(err)), 'start');
    }
  }

  getThreadId(): string | null {
    return this.threadId;
  }

  /** 是否有进行中 turn（agent/status 的 activeTurnCount 计数）。 */
  hasActiveTurn(): boolean {
    return this.turnActive;
  }
}
