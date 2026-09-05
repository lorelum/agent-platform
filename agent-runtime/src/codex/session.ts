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
      let deltaBuf = '';
      let itemsCount = 0;
      for await (const evt of stream) {
        switch (evt.type) {
          case 'turn.completed': {
            if (deltaBuf) {
              events.onDelta(deltaBuf);
              deltaBuf = '';
            }
            events.onEnded({ usage: evt.usage, itemsCount });
            return;
          }
          default: {
            // 其它事件：抽文本增量（reasoning/text），聚合后按 delta 发
            const item = (evt as { item?: { type?: string; text?: string; summary?: { text?: string }[] } }).item;
            if (item?.type === 'message' && item.text) {
              deltaBuf += item.text;
              itemsCount++;
              // 增量 flush：每收一条 message 发一次 delta（避免攒太久）
              events.onDelta(item.text);
            } else if (item?.type === 'reasoning' && item.summary) {
              const s = item.summary.map((x) => x.text ?? '').join('');
              if (s) {
                deltaBuf += s;
                events.onDelta(s);
              }
            }
          }
        }
      }
      // 流正常结束但没 turn.completed（理论不发生）——兜底
      if (deltaBuf) events.onDelta(deltaBuf);
      events.onEnded({ itemsCount });
    } catch (err) {
      events.onError(err instanceof Error ? err : new Error(String(err)));
    }
  }

  getThreadId(): string | null {
    return this.threadId;
  }
}
