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
  onError: (err: Error) => void;
};

/** 一个 codex 会话（一个 thread）。 */
export class CodexSession {
  private client: AppServerBackend;
  private threadId: string | null = null;
  private turnId: string | null = null;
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
      // turn/started：记 turnId（interrupt 需要）
      this.client.onNotification('turn/started', (p) => {
        const evt = p as { threadId: string; turn?: { id: string } };
        if (evt.threadId !== threadId) return;
        if (evt.turn?.id) this.turnId = evt.turn.id;
      });
      this.client.onNotification('turn/completed', (p) => {
        const evt = p as { threadId: string; usage?: unknown };
        if (evt.threadId !== threadId) return;
        this.turnActive = false;
        this.turnId = null;
        events.onEnded({ usage: evt.usage });
      });
      this.client.onNotification('turn/failed', (p) => {
        const evt = p as { threadId: string; error?: { message?: string } };
        if (evt.threadId !== threadId) return;
        this.turnActive = false;
        this.turnId = null;
        events.onError(new Error(evt.error?.message ?? 'turn failed'));
      });

      // turn/start（发消息，事件异步流回）
      this.turnActive = true;
      const input = params.input ? [{ type: 'text', text: params.input }] : [];
      await this.client.startTurn(threadId, input);
    } catch (err) {
      events.onError(err instanceof Error ? err : new Error(String(err)));
    }
  }

  /** steer：中途插话（当前 turn 进行中）。 */
  async steer(input: string): Promise<void> {
    if (!this.threadId) throw new Error('会话未启动');
    if (!this.turnActive) throw new Error('当前无进行中 turn，无法 steer');
    await this.client.steer(this.threadId, [{ type: 'text', text: input }]);
  }

  /** interrupt：打断当前 turn。 */
  async interrupt(): Promise<void> {
    if (!this.threadId) throw new Error('会话未启动');
    if (!this.turnActive || !this.turnId) throw new Error('当前无进行中 turn，无法 interrupt');
    await this.client.interrupt(this.threadId, this.turnId);
  }

  getThreadId(): string | null {
    return this.threadId;
  }

  /** 当前 turn（session/status，#88）：active 返回对象（turnId 可能尚未观察到），
   * 非 active 返回 null——与「无法确认」的 unknown 语义区分（live+null=已知无）。 */
  currentTurn(): { turnId: string | null } | null {
    return this.turnActive ? { turnId: this.turnId } : null;
  }

  /** 是否有进行中 turn（agent/status 的 activeTurnCount 计数）。 */
  hasActiveTurn(): boolean {
    return this.turnActive;
  }
}
