/**
 * NDJSON stdio JSON-RPC 边界（ipc/ipc.schema.json 契约）
 *
 * Go 编排面 spawn 本进程，经 stdin/stdout 走 NDJSON（每行一个 JSON）：
 * - 有 id = 请求（Go → TS），需回响应（同 id + result/error）
 * - 无 id + 有 method = 事件（TS → Go，主动通知）
 *
 * 注意：任何 console.log 都会污染 stdout（破坏 NDJSON）——日志必须走 stderr。
 */

import { createInterface } from 'node:readline';
import { Writable } from 'node:stream';

export type IpcRequest = {
  id: number;
  method: string;
  params?: Record<string, unknown>;
};

export type IpcEvent = {
  method: string;
  params?: Record<string, unknown>;
};

type Handler = (params: Record<string, unknown>, id: number) => Promise<unknown>;

export class IpcServer {
  private out: Writable;
  private handlers = new Map<string, Handler>();
  private nextId = 0;

  constructor(out: Writable = process.stdout) {
    this.out = out;
  }

  /** 注册方法处理器（如 ping、session/start） */
  on(method: string, handler: Handler): void {
    this.handlers.set(method, handler);
  }

  /** 开始从 stdin 读 NDJSON 请求。resolve 一个 promise 当 stdin 关闭（Go 侧退出）。 */
  start(input: NodeJS.ReadableStream = process.stdin): Promise<void> {
    const rl = createInterface({ input, crlfDelay: Infinity });

    rl.on('line', (line) => {
      const trimmed = line.trim();
      if (!trimmed) return;
      let msg: unknown;
      try {
        msg = JSON.parse(trimmed);
      } catch {
        // 坏行：非致命（不污染流），跳过
        return;
      }
      const req = msg as IpcRequest;
      if (typeof req.id !== 'number' || typeof req.method !== 'string') return;
      void this.dispatch(req);
    });

    return new Promise((resolve) => rl.on('close', resolve));
  }

  private async dispatch(req: IpcRequest): Promise<void> {
    const handler = this.handlers.get(req.method);
    if (!handler) {
      this.sendResponse(req.id, null, { code: -32601, message: `method not found: ${req.method}` });
      return;
    }
    try {
      const result = await handler(req.params ?? {}, req.id);
      this.sendResponse(req.id, result ?? null, null);
    } catch (err) {
      this.sendResponse(req.id, null, {
        code: -32000,
        message: err instanceof Error ? err.message : String(err),
      });
    }
  }

  private sendResponse(id: number, result: unknown, error: { code: number; message: string } | null): void {
    const msg = error ? { id, error } : { id, result };
    this.writeLine(msg);
  }

  /** 发事件（TS → Go 通知，无 id） */
  emit(method: string, params?: Record<string, unknown>): void {
    this.writeLine({ method, params });
  }

  private writeLine(obj: unknown): void {
    this.out.write(JSON.stringify(obj) + '\n');
  }
}
