/**
 * codex 会话适配（TS 会话面，@openai/codex-sdk 官方）
 *
 * 一个 CodexSession = 一个 codex thread。runStreamed 的事件（item 增量/
 * turn 完成）由调用方转成 IPC 事件流回 Go（ipc/ipc.schema.json 契约）。
 *
 * 模型配置（D14 零密钥）：codex CLI 读 ~/.codex/config.toml（base_url 走
 * llm-gateway 无 key）——本模块不持任何上游密钥。
 */

import { Codex } from '@openai/codex-sdk';

export type SessionStartParams = {
  cwd?: string;
  model?: string;
  input?: string;
};

export type SessionEvents = {
  onStarted: (threadId: string) => void;
  onDelta: (delta: string) => void;
  onEnded: (info: { usage?: unknown; itemsCount?: number }) => void;
  onError: (err: Error) => void;
};

/** 单个 codex 会话（一个 thread）的封装。 */
export class CodexSession {
  private codex: Codex;
  private threadId: string | null = null;

  constructor() {
    this.codex = new Codex();
  }

  /** 起一个新 thread 并跑一轮（runStreamed 转发事件）。 */
  async start(params: SessionStartParams, events: SessionEvents): Promise<void> {
    try {
      const thread = this.codex.startThread({
        model: params.model,
        workingDirectory: params.cwd,
        // cwd 可能是任意目录（非 git repo）——跳过信任检查（用户经控制面显式发起）
        skipGitRepoCheck: true,
      });
      this.threadId = thread.id ?? null;
      if (this.threadId) events.onStarted(this.threadId);

      const { events: stream } = await thread.runStreamed(params.input ?? 'hi');
      let itemsCount = 0;
      for await (const evt of stream) {
        switch (evt.type) {
          case 'turn.completed': {
            events.onEnded({ usage: evt.usage, itemsCount });
            return;
          }
          case 'turn.failed': {
            events.onError(
              new Error(evt.error?.message ?? 'codex turn failed'),
            );
            return;
          }
          case 'item.completed': {
            // 一条 item 完成 → 取文本增量发 delta（agent_message/reasoning）
            const item = evt.item;
            if (item?.type === 'agent_message' && item.text) {
              itemsCount++;
              events.onDelta(item.text);
            } else if (item?.type === 'reasoning' && item.text) {
              events.onDelta(item.text);
            }
          }
        }
      }
      // 流正常结束但没 turn.completed/failed（理论不发生）——兜底结束
      events.onEnded({ itemsCount });
    } catch (err) {
      events.onError(err instanceof Error ? err : new Error(String(err)));
    }
  }

  getThreadId(): string | null {
    return this.threadId;
  }
}
