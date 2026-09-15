/**
 * codex app-server 客户端（TS 会话面，方向修正 B——见 #43）
 *
 * spawn codex app-server（stdio:// 常驻），JSON-RPC 2.0 通信：
 * - thread/start → turn/start → 收事件流（item 增量）
 * - turn/steer（中途插话）/ turn/interrupt（打断）
 *
 * app-server 是 codex 官方 server 模式（experimental），支持会话控制——
 * 替代 #41 的 codex-sdk（无 steer/interrupt）。客户端类型用内联（够用），
 * 完整协议类型可按需 codex app-server generate-ts 生成（CI 侧，不入库）。
 */

import { spawn, execFileSync, type ChildProcess } from 'node:child_process';
import { createInterface } from 'node:readline';
import { existsSync } from 'node:fs';

export type AppServerEvents = {
  onNotification: (method: string, params: unknown) => void;
};

type Pending = {
  resolve: (result: unknown) => void;
  reject: (err: Error) => void;
};

/** initialize 握手的 clientInfo（stdio / ws 两实现共用单一源）。 */
export const CLIENT_INFO = { name: 'agent-runtime', version: '0.1.0' } as const;

// Windows 下 codex 是 .cmd shim（node 不直接 spawn .cmd）；解析到真实
// codex.js（node 脚本）用 node 跑——无 shell、无注入面、无 deprecation warning。
// 路径经 `npm root -g` 解析（无机器特定硬编码）；解析失败回退 codex.cmd+shell。
function resolveCodexInvocation(): { cmd: string; args: string[]; shell: boolean } {
  if (process.platform === 'win32') {
    try {
      // npm.cmd 是 .cmd——execFileSync 需 shell:true（命令固定无注入）
      const npmRoot = execFileSync('npm.cmd', ['root', '-g'], {
        encoding: 'utf8',
        shell: true,
      }).trim();
      const codexJs = `${npmRoot}\\@openai\\codex\\bin\\codex.js`;
      if (existsSync(codexJs)) {
        return { cmd: process.execPath, args: [codexJs], shell: false }; // node codex.js
      }
    } catch (err) {
      // npm root 解析失败 → stderr 留痕（防静默回退难排查）
      process.stderr.write(`[appserver] npm root 解析失败，回退 codex.cmd: ${err instanceof Error ? err.message : String(err)}\n`);
    }
    return { cmd: 'codex.cmd', args: [], shell: true };
  }
  return { cmd: 'codex', args: [], shell: false };
}

/** codex app-server 后端连接（#92）：stdio spawn（开发态）与 ws 客户端
 *（部署态，ws://127.0.0.1:4500 + Bearer）共用形态——CodexSession 只依赖此接口。 */
export type AppServerBackend = {
  startThread(params: Record<string, unknown>): Promise<string>;
  startTurn(threadId: string, input: unknown[]): Promise<void>;
  steer(threadId: string, input: unknown[]): Promise<void>;
  interrupt(threadId: string, turnId: string): Promise<void>;
  call(method: string, params: unknown): Promise<unknown>;
  onNotification(method: string, handler: (params: unknown) => void): void;
  /** 子进程存活 / ws 连接开。 */
  readonly connected: boolean;
  /** 断连后重连成功的回调注册（#126 对账钩子）；stdio 形态无重连，注册不触发。 */
  onReconnected(handler: () => void): void;
  stop(): void;
};

export class AppServerClient implements AppServerBackend {
  private proc: ChildProcess;
  private rl: ReturnType<typeof createInterface>;
  private nextId = 0;
  private pending = new Map<number, Pending>();
  private handlers = new Map<string, Set<(params: unknown) => void>>();
  private ready: Promise<void>;
  /** 子进程已退出/启动失败（agent/status 的 connected 判据）。 */
  private exited = false;

  constructor() {
    const inv = resolveCodexInvocation();
    const appArgs = inv.args.concat(['app-server', '--listen', 'stdio://']);
    this.proc = spawn(inv.cmd, appArgs, {
      stdio: ['pipe', 'pipe', 'inherit'],
      shell: inv.shell,
    });
    this.rl = createInterface({ input: this.proc.stdout!, crlfDelay: Infinity });

    this.rl.on('line', (line) => {
      const trimmed = line.trim();
      if (!trimmed) return;
      let msg: { id?: number; method?: string; result?: unknown; error?: { message: string }; params?: unknown };
      try {
        msg = JSON.parse(trimmed);
      } catch {
        return;
      }
      if (msg.id !== undefined) {
        // 响应
        const p = this.pending.get(msg.id);
        if (p) {
          this.pending.delete(msg.id);
          if (msg.error) p.reject(new Error(msg.error.message));
          else p.resolve(msg.result);
        }
      } else if (msg.method) {
        // 通知：分发到该 method 的全部 handler（多会话各自订阅）
        const set = this.handlers.get(msg.method);
        if (set) for (const h of set) h(msg.params);
      }
    });

    // spawn 失败（codex 不在 PATH 等）→ 拒绝所有 pending + 抛给调用方
    this.proc.on('error', (err) => {
      this.exited = true;
      for (const p of this.pending.values()) p.reject(err);
      this.pending.clear();
    });

    // 进程退出 → 拒绝所有 pending（防悬挂）
    this.proc.on('exit', () => {
      this.exited = true;
      for (const p of this.pending.values()) p.reject(new Error('app-server 进程退出'));
      this.pending.clear();
    });

    // 等 initialize 完成（协议握手）；提前 catch 防 unhandled rejection
    this.ready = this.initialize();
    this.ready.catch(() => {
      /* 错误经 call 传播给调用方 */
    });
  }

  private async initialize(): Promise<void> {
    await this.call('initialize', {
      clientInfo: CLIENT_INFO,
    });
  }

  async call(method: string, params: unknown): Promise<unknown> {
    await this.ready;
    const id = ++this.nextId;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.proc.stdin!.write(JSON.stringify({ id, method, params }) + '\n');
    });
  }

  /** 注册通知处理器（如 item 事件、turn 事件）。 */
  onNotification(method: string, handler: (params: unknown) => void): void {
    let set = this.handlers.get(method);
    if (!set) {
      set = new Set();
      this.handlers.set(method, set);
    }
    set.add(handler);
  }

  /** thread/start → 返回 threadId。 */
  async startThread(params: Record<string, unknown>): Promise<string> {
    const res = (await this.call('thread/start', params)) as { thread: { id: string } };
    return res.thread.id;
  }

  /** turn/start：发消息并等 turn 完成（事件经 onNotification 流回）。 */
  async startTurn(threadId: string, input: unknown[]): Promise<void> {
    await this.call('turn/start', { threadId, input });
  }

  /** turn/steer：中途插话。 */
  async steer(threadId: string, input: unknown[]): Promise<void> {
    await this.call('turn/steer', { threadId, input });
  }

  /** turn/interrupt：打断当前 turn（需 threadId + turnId）。 */
  async interrupt(threadId: string, turnId: string): Promise<void> {
    await this.call('turn/interrupt', { threadId, turnId });
  }

  /** 子进程存活性（agent/status）：spawn 后未退出 = connected；退出/启动失败 = disconnected。 */
  get connected(): boolean {
    return !this.exited;
  }

  stop(): void {
    this.proc.kill();
  }

  onReconnected(_handler: () => void): void {
    // stdio 形态无重连概念：子进程退出即失联（connected=false），由上层
    // （编排面 session 状态机）收敛——此处 no-op 仅为对齐 AppServerBackend（#126）。
  }
}
