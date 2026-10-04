/**
 * codex app-server 的 ws 客户端（部署态，ADR 0002 选项 A / #92）。
 *
 * 连 worker 容器内常驻 app-server：ws://127.0.0.1:4500（同 Pod localhost），
 * 鉴权在升级请求头带 Authorization: Bearer（capability-token 形态，S0 spike
 * S6 验证：无/错 token → HTTP 401；浏览器形态 WebSocket API 做不到自定义
 * 头，故用 ws 包）。token 每次连接尝试重读 token 文件（轮换友好）。
 *
 * Only observes connection health for status/catalog reload; no session RPC or subscriptions.
 */

import { readFileSync } from 'node:fs';
import WebSocket from 'ws';

const CLIENT_INFO = { name: 'agent-runtime', version: '0.1.0' } as const;

const DEFAULT_WS_URL = 'ws://127.0.0.1:4500';
const DEFAULT_TOKEN_FILE = '/run/codex-ws-token';
const RECONNECT_BASE_MS = 1_000;
const RECONNECT_CAP_MS = 30_000;

type Pending = { resolve: (v: unknown) => void; reject: (e: Error) => void };

export class AppServerWsClient {
  private url: string;
  private tokenFile: string;
  private ws: WebSocket | null = null;
  // Also track the socket before initialize completes, so stop closes it.
  private socket: WebSocket | null = null;
  private nextId = 0;
  private pending = new Map<number, Pending>();
  private stopped = false;
  private reconnectDelay = RECONNECT_BASE_MS;
  private opening: Promise<WebSocket> | null = null;

  constructor(url = DEFAULT_WS_URL, tokenFile = DEFAULT_TOKEN_FILE) {
    this.url = url;
    this.tokenFile = tokenFile;
  }

  /** ws 连接开（agent/status 的 connected 判据）。 */
  get connected(): boolean {
    return this.ws !== null && this.ws.readyState === WebSocket.OPEN;
  }

  /** 建立（或复用）已开且已握手的连接；失败按退避重试直到成功或 stop。 */
  private open(): Promise<WebSocket> {
    if (this.connected && this.ws) return Promise.resolve(this.ws);
    if (this.opening) return this.opening;
    this.opening = (async (): Promise<WebSocket> => {
      for (;;) {
        if (this.stopped) throw new Error('app-server ws 客户端已停止');
        try {
          const ws = await this.handshake(this.readToken());
          // 逐连接 initialize 握手（live 实测修复）：app-server 视每条连接为
          // 新客户端，必须 initialize 完成后才视为 connected——
          // #94 传输层改造时 stdio 版构造函数内的握手语义未被带上。失败
          // 视为本次连接失败（关连接走既有退避），成功才发布 this.ws。
          try {
            if (this.stopped) throw new Error('app-server ws 客户端已停止');
            await this.initialize(ws);
            if (this.stopped || ws.readyState !== WebSocket.OPEN) {
              throw new Error('app-server ws 握手后连接已关闭');
            }
          } catch (err) {
            ws.terminate(); // 未握手连接不可用；close 事件由 onClose 收尾
            throw err;
          }
          this.ws = ws;
          this.reconnectDelay = RECONNECT_BASE_MS;
          return ws;
        } catch (err) {
          if (this.stopped) throw err;
          const delay = this.reconnectDelay;
          this.reconnectDelay = Math.min(this.reconnectDelay * 2, RECONNECT_CAP_MS);
          // 每次失败一行（cap 30s → ≤2 行/min）：建连卡死时现场可查——
          // #174 live 教训：静默重试让"判据为何恒 false"只能靠事后推断
          process.stderr.write(`[appserver-ws] 建连失败（${err instanceof Error ? err.message : String(err)}），${delay / 1000}s 后重试\n`);
          await new Promise<void>((resolve) => {
            setTimeout(resolve, delay).unref(); // 重试计时不得持住进程
          });
        }
      }
    })();
    const clear = () => {
      this.opening = null;
    };
    this.opening.then(clear, clear);
    return this.opening;
  }

  /** 单次握手：失败按退避等待后由 open 循环重试。 */
  private handshake(token: Buffer | null): Promise<WebSocket> {
    return new Promise<WebSocket>((resolve, reject) => {
      const ws = new WebSocket(this.url, {
        headers: token ? { Authorization: `Bearer ${token.toString('utf8')}` } : {},
      });
      this.socket = ws;
      const fail = (err: Error) => {
        if (this.socket === ws) this.socket = null;
        // CONNECTING 态被拒（HTTP 401 等）时 terminate 会抛——逐项防御，
        // 拒绝值恒为调用方给的 err，不带 ws 内部噪音
        try {
          ws.removeAllListeners();
        } catch {
          /* noop */
        }
        try {
          if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CLOSING) ws.terminate();
        } catch {
          /* 未建立即被拒：无 socket 可终止 */
        }
        reject(err);
      };
      ws.once('open', () => {
        ws.removeAllListeners('error');
        ws.on('message', (data) => this.onMessage(data.toString('utf8')));
        ws.on('close', () => this.onClose());
        ws.on('error', () => {
          /* close 随后触发，统一走 onClose */
        });
        resolve(ws);
      });
      ws.once('error', (err: Error) => fail(err));
      ws.once('unexpected-response', (_req, res) => {
        res.resume(); // 排空响应体，socket 随连接关闭
        fail(new Error(`app-server ws 升级被拒（HTTP ${res.statusCode}——鉴权或监听形态）`));
      });
    });
  }

  /** token 每次握手重读（Secret live patch 后经重连收敛）；读失败 = 无凭据尝试。 */
  private readToken(): Buffer | null {
    try {
      return readFileSync(this.tokenFile);
    } catch {
      return null;
    }
  }

  private onMessage(line: string): void {
    const trimmed = line.trim();
    if (!trimmed) return;
    let msg: { id?: number; result?: unknown; error?: { message: string } };
    try {
      msg = JSON.parse(trimmed) as typeof msg;
    } catch {
      return;
    }
    if (msg.id !== undefined) {
      const p = this.pending.get(msg.id);
      if (p) {
        this.pending.delete(msg.id);
        if (msg.error) p.reject(new Error(msg.error.message));
        else p.resolve(msg.result);
      }
      return;
    }
  }

  /** 断线：清握手配对 + 退避后自动重连，不请求/重放会话数据。 */
  private onClose(): void {
    const err = new Error('app-server ws 连接断开');
    for (const p of this.pending.values()) p.reject(err);
    this.pending.clear();
    this.ws = null;
    this.socket = null;
    if (this.stopped) return;
    const delay = this.reconnectDelay;
    this.reconnectDelay = Math.min(this.reconnectDelay * 2, RECONNECT_CAP_MS);
    process.stderr.write(`[appserver-ws] 连接断开，${delay / 1000}s 后重连\n`);
    setTimeout(() => {
      if (!this.stopped) void this.open().catch(() => {
        /* 失败已在 open 循环内退避重试 */
      });
    }, delay).unref();
  }

  /** Only internal initialize requests have response pairing. */
  private initialize(ws: WebSocket): Promise<unknown> {
    const id = ++this.nextId;
    return new Promise<unknown>((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      ws.send(JSON.stringify({ id, method: 'initialize', params: { clientInfo: CLIENT_INFO } }), (err) => {
        if (err) {
          this.pending.delete(id);
          reject(err);
        }
      });
    });
  }

  /**
   * 启动即预热建连（#174 v2.12 live 教训）：懒连接下空闲容器的 connected
   * 恒为 false——agent/status 对健康容器谎报 disconnected，agent/reload-catalog
   * 的生效判据误判失败退回全量 pod 重建（实际重启早已成功，45s/90s 预算怎么
   * 加都烧完）。open() 的无限退避天然容忍 app-server 未就绪的启动窗口。
   */
  warmup(): void {
    if (this.stopped) return;
    void this.open().then(
      () => process.stderr.write('[appserver-ws] 预热建连成功\n'),
      (err) => {
        // open() 仅在 stopped 时抛出——stop 与 warmup 并发的收尾，非故障
        process.stderr.write(`[appserver-ws] 预热终止：${err instanceof Error ? err.message : String(err)}\n`);
      },
    );
  }

  stop(): void {
    this.stopped = true;
    const err = new Error('app-server ws 客户端已停止');
    for (const p of this.pending.values()) p.reject(err);
    this.pending.clear();
    this.socket?.terminate();
    this.socket = null;
    this.ws = null;
  }
}
