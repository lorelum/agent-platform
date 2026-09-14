/**
 * IPC 会话列表（#114）：session/list → 透传 codex app-server thread/list。
 *
 * 数据源为 rollout 磁盘全量（status notLoaded 佐证）——覆盖所有入口的会话
 *（含手机通道：与编排面共用同一 pod 的 ~/.codex/sessions 存储）。
 *
 * 投影边界（issue #114）：只透出 threadId / preview / model / reasoningEffort /
 * createdAt / updatedAt / status / name 与分页游标；path / cwd / gitInfo 等
 * 文件系统与本地环境细节不透出（最小面，防泄漏）。
 */

import type { IpcServer } from '../ipc/index.js';

/** thread/list 的调用参数（分页白名单，原样透传 app-server）。 */
export type ThreadListParams = {
  limit?: number;
  cursor?: string;
};

/** 单条会话的最小投影（HTTP 端点响应字段与此一一对应）。 */
export type ThreadSummary = {
  threadId: string;
  name: string | null;
  preview: string | null;
  model: string | null;
  reasoningEffort: string | null;
  createdAt: number | null;
  updatedAt: number | null;
  status: unknown;
};

export type ThreadListResult = {
  threads: ThreadSummary[];
  nextCursor: string | null;
  backwardsCursor: string | null;
};

/** AppServerBackend 的结构化依赖（call 通用通道；测试注入 fake）。 */
export type ThreadsAppServer = {
  call(method: string, params: unknown): Promise<unknown>;
};

/** app-server thread/list 响应的窄化（只声明消费的字段）。 */
type RawThreadList = {
  data?: unknown;
  nextCursor?: unknown;
  backwardsCursor?: unknown;
};

type RawThread = {
  id?: unknown;
  name?: unknown;
  preview?: unknown;
  model?: unknown;
  reasoningEffort?: unknown;
  createdAt?: unknown;
  updatedAt?: unknown;
  status?: unknown;
};

const asString = (v: unknown): string | null => (typeof v === 'string' ? v : null);
const asNumber = (v: unknown): number | null => (typeof v === 'number' ? v : null);

function narrowThread(raw: unknown): ThreadSummary | null {
  if (typeof raw !== 'object' || raw === null) return null;
  const t = raw as RawThread;
  const id = asString(t.id);
  if (id === null || id === '') return null; // 无 id 条目不可用，跳过（不整链失败）
  return {
    threadId: id,
    name: asString(t.name),
    preview: asString(t.preview),
    model: asString(t.model),
    reasoningEffort: asString(t.reasoningEffort),
    createdAt: asNumber(t.createdAt),
    updatedAt: asNumber(t.updatedAt),
    status: t.status,
  };
}

/** 注册 session/list 处理器：分页参数白名单透传，响应最小投影。 */
export function registerThreadsHandlers(server: IpcServer, deps: { appServer: ThreadsAppServer }): void {
  const { appServer } = deps;

  server.on('session/list', async (params) => {
    const p = (params ?? {}) as ThreadListParams;
    const request: ThreadListParams = {};
    if (typeof p.limit === 'number') request.limit = p.limit;
    if (typeof p.cursor === 'string') request.cursor = p.cursor;

    const raw = await appServer.call('thread/list', request);
    if (typeof raw !== 'object' || raw === null) {
      throw new Error('thread/list 响应形态不符（非对象）');
    }
    const doc = raw as RawThreadList;
    if (!Array.isArray(doc.data)) {
      throw new Error('thread/list 响应形态不符（缺 data 数组）');
    }
    const threads: ThreadSummary[] = [];
    for (const item of doc.data) {
      const summary = narrowThread(item);
      if (summary !== null) threads.push(summary);
    }
    return {
      threads,
      nextCursor: asString(doc.nextCursor),
      backwardsCursor: asString(doc.backwardsCursor),
    } satisfies ThreadListResult;
  });
}
