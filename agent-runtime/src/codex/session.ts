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
      this.client.onNotification('turn/completed', (p) => {
        const evt = p as { threadId: string; usage?: unknown };
        if (evt.threadId !== threadId) return;
        this.turnActive = false;
        events.onEnded({ usage: evt.usage });
      });
      this.client.onNotification('turn/failed', (p) => {
        const evt = p as { threadId: string; error?: { message?: string } };
        if (evt.threadId !== threadId) return;
        this.turnActive = false;
        events.onError(new Error(evt.error?.message ?? 'turn failed'), 'turn');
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
