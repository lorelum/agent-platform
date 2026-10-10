/**
 * IPC catalog 热载方法（#174）：agent/reload-catalog。
 *
 * 生效语义：catalog 对 codex 为 startup-only（进程只在启动时读
 * model-catalog.json），本方法把「生效」从 pod 重建降级为 pod 内进程重启
 * ——pod 与可写层不动，IPC 通道（本进程）无感。
 *
 * 步骤：等 /etc/codex-config/model-catalog.json 内容 hash 与期望一致
 * （kubelet 对目录挂载 ConfigMap 的刷新窗口，秒级~1min）→ supervisorctl
 * 重启 codex-app-server 与 paseo-daemon（paseo 自 spawn 的 codex stdio 实例
 * 同为启动时读 catalog，#174 拍板同批对齐）→ 等 app-server ws 重连成功
 * （新进程 + 新 catalog 的活体证明，supervisorctl 返回 ≠ 4500 就绪）→ 应答。
 *
 * 幂等：期望 hash 与本进程上次成功生效值相同 → 不重启直接应答
 * restarted=false（进程内存态；agent-runtime 自身重启后丢失，首次会多一次
 * 重启——由 CP 侧全量重建/重入语义覆盖，可接受）。
 *
 * 失败（hash 等待超时 / supervisorctl 失败 / 重连超时）以 -32000 上抛，
 * 由 CP 统一退回全量 pod 重建兜底（不静默半完成）。日志走 stderr
 * （IPC 纪律：stdout 是帧通道）。
 */

import { createHash } from 'node:crypto';
import type { IpcServer } from '../ipc/index.js';

/** 结构化依赖（测试注入 fake，不经 as 逃逸）。 */
export type ReloadCatalogDeps = {
  /** app-server 连接判据（tcp 形态 = ws 客户端 connected）。 */
  readonly appServer: { readonly connected: boolean };
  /** model-catalog.json 文件路径（per-worker ConfigMap 目录挂载）。 */
  readonly catalogFile: string;
  /** supervisord 配置路径（显式 -c，不依赖发行版默认搜索路径）。 */
  readonly supervisorConfig: string;
  /** 执行 supervisorctl（生产 execFile；输出回 stderr，不碰 stdout）。 */
  readonly supervisorctl: (args: string[]) => Promise<void>;
  /** 读 catalog 文件（生产 readFileSync；抛错 = 暂不可读，轮询重试）。 */
  readonly readCatalog: () => Buffer;
  /** 等待（测试假时钟注入点）。 */
  readonly sleep: (ms: number) => Promise<void>;
  /** hash 等待上限（kubelet 刷新窗口 + 余量）。 */
  readonly hashWaitMs: number;
  /** 重连等待上限。 */
  readonly reconnectWaitMs: number;
  /** 轮询间隔。 */
  readonly pollIntervalMs: number;
};

/** 重启的两个 supervisord program：codex 会话面 + paseo 通道的 codex 实例。 */
const RELOAD_PROGRAMS = ['codex-app-server', 'paseo-daemon'] as const;

function sha256Hex(buf: Buffer): string {
  return createHash('sha256').update(buf).digest('hex');
}

/** 期望 hash 形态校验（64 位小写 hex）；不合法 = 调用方（CP）侧 bug，显式拒绝。 */
function parseCatalogSHA(params: Record<string, unknown>): string | null {
  const v = params.catalogSHA256;
  if (typeof v !== 'string' || !/^[0-9a-f]{64}$/.test(v)) return null;
  return v;
}

async function waitCatalogHash(deps: ReloadCatalogDeps, want: string): Promise<void> {
  const start = Date.now();
  for (;;) {
    try {
      if (sha256Hex(deps.readCatalog()) === want) return;
    } catch {
      // 文件暂不可读（kubelet 原子换 ..data 的窗口）——按未匹配继续等
    }
    if (Date.now() - start >= deps.hashWaitMs) {
      throw new Error(`等待 model-catalog.json 刷新超时（${deps.hashWaitMs}ms 内 hash 未匹配）`);
    }
    await deps.sleep(deps.pollIntervalMs);
  }
}

async function waitReconnected(deps: ReloadCatalogDeps): Promise<void> {
  const start = Date.now();
  let lastReport = start;
  while (!deps.appServer.connected) {
    const now = Date.now();
    if (now - start >= deps.reconnectWaitMs) {
      throw new Error(`等待 app-server 重连超时（${deps.reconnectWaitMs}ms）`);
    }
    // forensics（#174 live 教训：兜底重建会删旧 pod 日志，重连等待的现场必须在
    // 当时就落到 stderr）：每 10s 一条进度，超时后回看有据可查
    if (now - lastReport >= 10_000) {
      process.stderr.write(`[reload-catalog] 仍在等待 app-server 重连（已等 ${Math.round((now - start) / 1000)}s / 预算 ${Math.round(deps.reconnectWaitMs / 1000)}s）\n`);
      lastReport = now;
    }
    await deps.sleep(deps.pollIntervalMs);
  }
}

/** 注册 catalog 热载方法处理器（仅 tcp 部署态调用方注册——stdio 开发态无 supervisord）。 */
export function registerReloadCatalog(server: IpcServer, deps: ReloadCatalogDeps): void {
  let lastApplied: string | null = null;
  // 串行化：并发 reload 重叠会造成 lastApplied 与实际进程状态错位
  let inflight: Promise<unknown> = Promise.resolve();

  server.on('agent/reload-catalog', (params) => {
    const run = async (): Promise<unknown> => {
      const want = parseCatalogSHA(params);
      if (want === null) {
        throw new Error('catalogSHA256 缺失或非 64 位小写 hex');
      }
      if (want === lastApplied) {
        process.stderr.write(`[reload-catalog] hash 已生效，跳过重启\n`);
        return { restarted: false };
      }
      await waitCatalogHash(deps, want);
      await deps.supervisorctl(['-c', deps.supervisorConfig, 'restart', ...RELOAD_PROGRAMS]);
      await waitReconnected(deps);
      lastApplied = want;
      process.stderr.write(`[reload-catalog] 已生效（hash ${want.slice(0, 12)}…，重启 ${RELOAD_PROGRAMS.join('+')}）\n`);
      return { restarted: true };
    };
    const next = inflight.then(run, run);
    inflight = next.then(
      () => undefined,
      () => undefined,
    );
    return next;
  });
}
