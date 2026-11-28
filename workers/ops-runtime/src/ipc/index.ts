/**
 * NDJSON IPC 边界（contracts/ipc/worker-ops.schema.json 契约；ADR 0005 双传输同构）
 *
 * 帧协议：每行一个 JSON。有 id = 请求（Go → TS），回响应（同 id + result/error）；
 * 无 id + 有 method = 事件（TS → Go，主动通知）。
 *
 * 双传输：
 * - stdio（开发态）：单连接、免鉴权（同进程树信任）、构造即 active；
 * - tcp（部署态 :4600）：hello 首帧鉴权（token 投影文件每次握手重读），
 *   单活跃连接——新认证成功才接管 active 并驱逐旧连接，仅认证成功可驱逐。
 *
 * 安全底线（未认证防线）：非 hello 帧即断、hello deadline、4 MiB 增量帧上限
 * （字节层生效，不是整行组装后的检查）；认证失败不得影响在途 active 连接。
 *
 * 纪律：任何 console.log 都会污染 stdout（stdio 模式即 IPC 通道）——日志走 stderr。
 */

import { AsyncLocalStorage } from 'node:async_hooks';
import { createHash, randomUUID, timingSafeEqual } from 'node:crypto';
import net from 'node:net';
import type { Readable, Writable } from 'node:stream';

export const PROTOCOL_VERSION = 4;
export const MAX_FRAME_BYTES = 4 * 1024 * 1024;
export const DEFAULT_HELLO_DEADLINE_MS = 10_000;

const paseoGrant = new AsyncLocalStorage<string>();

/** The grant belongs only to the authenticated IPC request carrying it. */
export function currentPaseoMaintenanceGrant(): string | undefined {
  return paseoGrant.getStore();
}

// JSON-RPC 错误码（与 worker-ops.schema.json / internal/adapters/workerops 对齐）
const ErrCode = {
  business: -32000,
  authRejected: -32001,
  versionMismatch: -32002,
  methodNotFound: -32601,
} as const;

export type IpcRequest = {
  id: number;
  method: string;
  params?: Record<string, unknown>;
};

type Handler = (params: Record<string, unknown>, id: number) => Promise<unknown>;

/** 运行时实例信息（hello 响应携带；runtimeInstanceId 每进程随机——旧实例过滤/审计关联）。 */
export type RuntimeInfo = {
  runtimeInstanceId: string;
  runtimeVersion: string;
  podUID?: string;
};

function log(msg: string): void {
  process.stderr.write(`[ipc] ${msg}\n`);
}

/** 增量分行器：字节层累积，超限即回调（内存上限不等整行组装完）。 */
class LineReader {
  private buf: Buffer = Buffer.alloc(0);
  private stopped = false;

  constructor(input: Readable, onLine: (line: string) => void, onOversize: () => void) {
    input.on('data', (chunk: Buffer) => {
      if (this.stopped) return;
      this.buf = this.buf.length === 0 ? chunk : Buffer.concat([this.buf, chunk]);
      let nl = this.buf.indexOf(0x0a);
      while (nl >= 0) {
        const frame = this.buf.subarray(0, nl);
        // 帧长检查在分发之前：换行与超限字节同批到达的完整超限帧同样拒绝（review F1）
        if (frame.length > MAX_FRAME_BYTES) {
          this.stopped = true;
          onOversize();
          return;
        }
        const line = frame.toString('utf8').trim();
        this.buf = this.buf.subarray(nl + 1);
        if (line) onLine(line);
        nl = this.buf.indexOf(0x0a);
      }
      if (this.buf.length > MAX_FRAME_BYTES) {
        this.stopped = true;
        onOversize();
      }
    });
    input.on('error', (err: Error) => log(`stream error: ${err.message}`));
  }
}

/** 帧的宽松形状（窄化用；字段类型由使用点逐个判定）。 */
type Frame = { id?: unknown; method?: unknown; params?: unknown };

function asFrame(v: unknown): Frame | null {
  if (typeof v !== 'object' || v === null) return null;
  return v as Frame; // Frame 字段全为 unknown，属性访问由使用点 typeof 判定
}

function frameParams(req: Frame): Record<string, unknown> {
  if (typeof req.params !== 'object' || req.params === null) return {};
  return req.params as Record<string, unknown>;
}

type ConnectionStreams = {
  input: Readable;
  output: Writable;
  /** 断开本连接（stdio 形态为停读；tcp 为销毁 socket） */
  close: () => void;
};

/** 一条 IPC 连接：分行、（tcp）认证门、请求分发、响应写回本连接。 */
class Connection {
  authenticated: boolean;
  closed = false;
  private helloTimer: NodeJS.Timeout | null = null;

  constructor(
    private readonly server: IpcServer,
    private readonly streams: ConnectionStreams,
  ) {
    this.authenticated = !server.requireAuth;
    new LineReader(streams.input, (l) => this.handleLine(l), () => this.destroy('frame_too_large'));
    if (!this.authenticated) {
      this.helloTimer = setTimeout(() => this.destroy('hello_deadline'), server.helloDeadlineMs);
    }
    streams.input.on('close', () => {
      this.closed = true;
      this.clearTimer();
      server.onConnectionClosed(this);
    });
  }

  private clearTimer(): void {
    if (this.helloTimer) {
      clearTimeout(this.helloTimer);
      this.helloTimer = null;
    }
  }

  /** 断开并留痕（原因分类枚举，不含载荷/token——日志红线）。 */
  private destroy(reason: string): void {
    log(`connection destroyed: ${reason}`);
    this.clearTimer();
    this.closed = true;
    this.streams.close();
  }

  /** 拒绝握手：先保证错误帧完整写出（end 排空未决写）再关闭——destroy 会丢弃未决写（review S1）。 */
  private reject(reason: string): void {
    log(`connection rejected: ${reason}`);
    this.clearTimer();
    this.closed = true;
    this.streams.output.end();
    // end 后对端若迟迟不关，兜底强断
    setTimeout(() => this.streams.close(), 2000).unref();
  }

  /** 被新认证连接驱逐（单活跃所有权，ADR 0005）。 */
  evict(): void {
    this.destroy('evicted');
  }

  /** 服务关闭时断开。 */
  shutdown(): void {
    this.destroy('server_shutdown');
  }

  private handleLine(line: string): void {
    let msg: unknown;
    try {
      msg = JSON.parse(line);
    } catch {
      return; // 坏行跳过（不污染流）
    }
    const req = asFrame(msg);
    if (!req || typeof req.method !== 'string') return;
    if (req.method === 'hello') {
      this.handleHello(req);
      return;
    }
    if (!this.authenticated) {
      // 未认证防线：非 hello 即断（fail-closed）
      this.destroy('unauthenticated_non_hello');
      return;
    }
    if (typeof req.id !== 'number') return;
    void this.dispatch({ id: req.id, method: req.method, params: frameParams(req) });
  }

  private handleHello(req: Frame): void {
    const id = typeof req.id === 'number' ? req.id : -1;
    const params = frameParams(req);
    if (params.protocolVersion !== PROTOCOL_VERSION) {
      this.respondError(id, ErrCode.versionMismatch, `protocolVersion 不匹配（对端 ${String(params.protocolVersion)}，本端 ${PROTOCOL_VERSION}）`);
      this.reject('version_mismatch');
      return;
    }
    if (this.server.requireAuth && !this.tokenMatches(params.token)) {
      // 仅断本连接——认证失败不得影响在途 active；错误帧先送达再关闭
      this.respondError(id, ErrCode.authRejected, 'auth failed');
      this.reject('auth_rejected');
      return;
    }
    this.clearTimer();
    this.authenticated = true;
    this.respond(id, { ok: true, protocolVersion: PROTOCOL_VERSION, ...this.server.info });
    this.server.activate(this); // 认证成功 → 接管 active（驱逐旧连接）
  }

  /** token 校验：sha256 后 constant-time 比较（等长无长度泄漏）；文件重读由 tokenProvider 负责。 */
  private tokenMatches(token: unknown): boolean {
    const expect = this.server.tokenProvider?.();
    // 空凭据（空文件 / 空 token）直接拒绝——不得把空串当有效凭据（review F2）
    if (expect === null || expect === undefined || expect.length === 0) return false;
    if (typeof token !== 'string' || token.length === 0) return false;
    const a = createHash('sha256').update(expect).digest();
    const b = createHash('sha256').update(token, 'utf8').digest();
    return timingSafeEqual(a, b);
  }

  private async dispatch(req: IpcRequest): Promise<void> {
    const handler = this.server.handlers.get(req.method);
    if (!handler) {
      this.respondError(req.id, ErrCode.methodNotFound, `method not found: ${req.method}`);
      return;
    }
    try {
      const params = req.params ?? {};
      const grant = params.paseoMaintenanceGrant;
      const result = typeof grant === 'string' && grant.length <= 4096
        ? await paseoGrant.run(grant, handler, params, req.id)
        : await handler(params, req.id);
      this.respond(req.id, result ?? null);
    } catch (err) {
      this.respondError(req.id, ErrCode.business, err instanceof Error ? err.message : String(err));
    }
  }

  sendEvent(method: string, params?: Record<string, unknown>): void {
    this.writeLine({ method, params });
  }

  private respond(id: number, result: unknown): void {
    this.writeLine({ id, result });
  }

  private respondError(id: number, code: number, message: string): void {
    this.writeLine({ id, error: { code, message } });
  }

  private writeLine(obj: unknown): void {
    if (this.closed) return;
    this.streams.output.write(JSON.stringify(obj) + '\n');
  }
}

export class IpcServer {
  readonly handlers = new Map<string, Handler>();
  readonly info: RuntimeInfo;
  /** tcp 形态 = true（hello 必须带 token）；stdio 免鉴权（同进程树信任）。 */
  requireAuth = false;
  /** token 来源（每次 hello 调用 = 每次重读，轮换收敛依赖此语义）；返回 null = 拒绝。 */
  tokenProvider: (() => Buffer | null) | null = null;
  helloDeadlineMs = DEFAULT_HELLO_DEADLINE_MS;

  private active: Connection | null = null;
  private conns = new Set<Connection>();
  private netServer: net.Server | null = null;
  private closedResolve: (() => void) | null = null;

  constructor(runtimeVersion: string) {
    this.info = {
      runtimeInstanceId: randomUUID(),
      runtimeVersion,
      podUID: process.env.POD_UID || undefined,
    };
  }

  /** 注册方法处理器（如 ping、agent/status）。 */
  on(method: string, handler: Handler): void {
    this.handlers.set(method, handler);
  }

  /** 事件只发当前 active 连接（单活跃所有权，ADR 0005）。 */
  emit(method: string, params?: Record<string, unknown>): void {
    this.active?.sendEvent(method, params);
  }

  /** 已认证活跃连接数（agent/status，#88）：单活跃策略下恒 0 或 1。 */
  get authenticatedConnections(): 0 | 1 {
    return this.active !== null && !this.active.closed ? 1 : 0;
  }

  /** 通用挂载（stdio 与测试）：连接立即激活（免鉴权形态下即 active）。 */
  attach(input: Readable, output: Writable, close: () => void): void {
    this.addConnection({ input, output, close }, true);
  }

  /** stdio 形态：单连接、免鉴权、构造即 active（runtime.ready 启动事件可达）。 */
  attachStdio(): void {
    this.attach(process.stdin, process.stdout, () => {
      // stdio 通道协议性断裂（如超限帧）：退出让父进程 supervisor 观察到死亡并重启，
      // 而不是停在「不再读帧」的僵死态（review F3）
      process.exit(1);
    });
  }

  /** stdin 关闭（Go 侧退出）时 resolve。 */
  waitStdioClosed(): Promise<void> {
    return new Promise((resolve) => process.stdin.once('close', resolve));
  }

  /** 新连接认证成功 → 接管 active（驱逐旧连接；仅认证成功路径调用——驱逐即 fence）。 */
  activate(conn: Connection): void {
    const prev = this.active;
    if (prev && prev !== conn && !prev.closed) {
      log('新连接认证成功，驱逐旧 active 连接');
      prev.evict();
    }
    this.active = conn;
  }

  onConnectionClosed(conn: Connection): void {
    this.conns.delete(conn);
    if (this.active === conn) this.active = null;
  }

  private addConnection(streams: ConnectionStreams, activateNow: boolean): Connection {
    const conn = new Connection(this, streams);
    this.conns.add(conn);
    if (activateNow) this.activate(conn);
    return conn;
  }

  /** tcp 形态：监听并管理连接（未认证 deadline/增量帧上限/hello 门）。fail-closed：须先配置鉴权。 */
  async listen(port: number, host = '0.0.0.0'): Promise<number> {
    if (!this.requireAuth || !this.tokenProvider) {
      throw new Error('tcp 形态必须配置 requireAuth 与 tokenProvider（fail-closed）');
    }
    const srv = net.createServer((socket) => {
      this.addConnection({ input: socket, output: socket, close: () => socket.destroy() }, false);
    });
    return new Promise<number>((resolve, reject) => {
      srv.once('error', reject);
      srv.listen(port, host, () => {
        this.netServer = srv;
        const addr = srv.address();
        resolve(typeof addr === 'object' && addr !== null ? addr.port : port);
      });
    });
  }

  /** tcp 常驻形态：阻塞直到服务关闭（SIGTERM/SIGINT 触发）。 */
  async runUntilClosed(): Promise<void> {
    const srv = this.netServer;
    if (!srv) return;
    const closed = new Promise<void>((resolve) => {
      this.closedResolve = resolve;
      srv.once('close', resolve);
    });
    process.once('SIGTERM', () => void this.close());
    process.once('SIGINT', () => void this.close());
    await closed;
  }

  /** 关闭监听与全部连接（supervisord 停止路径）。 */
  async close(): Promise<void> {
    for (const conn of this.conns) conn.shutdown();
    this.conns.clear();
    const srv = this.netServer;
    if (!srv) return;
    await new Promise<void>((resolve) => srv.close(() => resolve()));
    this.closedResolve?.();
  }
}
