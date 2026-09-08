/**
 * codex app-server JSON-RPC 客户端（ws / stdio 双传输）——S0 spike 专用（issue #63）
 *
 * 协议形状以 worker 镜像 pin 版本 @openai/codex 0.153.4 生成的 v2 schema 为准：
 *   initialize {clientInfo:{name,version}}
 *   thread/start {cwd} → {thread:{id}}
 *   turn/start {threadId, input:[{type:'text',text}]}，事件经通知流回
 *   thread/resume {threadId}（按 id 重入：运行中的 thread 会"rejoin"并订阅更新）
 * 通知：turn/started、item/agentMessage/delta {threadId,turnId,itemId,delta}、
 *   item/completed、turn/completed {threadId, turn:{...}}。
 *
 * 与 agent-runtime/src/codex/appserver.ts（stdio、0.144 形状）的差异点本身是
 * spike 产出之一（协议漂移），见 README 结论。
 */
import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';
import { connectWs, WsConnection } from './ws.mjs';

export const CODEX_VERSION = '0.153.4';

/**
 * 以 npx 钉版本启动 codex 子进程（与 worker 镜像 pin 一致，不受全局安装版本影响）。
 * Windows 下 npx 是 .cmd（node 不能直接 spawn .cmd），经 cmd.exe /c 包一层。
 */
export function codexSpawnArgs(args) {
  if (process.platform === 'win32') {
    return { cmd: 'cmd.exe', args: ['/c', 'npx', '-y', `@openai/codex@${CODEX_VERSION}`, ...args] };
  }
  return { cmd: 'npx', args: ['-y', `@openai/codex@${CODEX_VERSION}`, ...args] };
}

/**
 * clientInfo.name 不是纯展示字段：app-server 会把它设为出站请求的 originator
 * 并拼进 User-Agent（initialize_processor.rs：set_default_originator(name)）。
 * 自建中转站有"仅限官方客户端"门禁，非官方名会被 403——因此统一用官方默认值
 * codex_cli_rs（本行为是 spike 发现之一，README 有记录）。
 */
const PROTOCOL_CLIENT_NAME = 'codex_cli_rs';

/** JSON-RPC 2.0 对端共用逻辑：请求配对 + 通知全量记录（场景分析的数据源）。 */
export class JsonRpcPeer {
  constructor() {
    this.nextId = 0;
    /** @type {Map<number, {resolve:(v:unknown)=>void, reject:(e:Error)=>void}>} */
    this.pending = new Map();
    /** 通知全量记录：{t, method, params}（含未知 method——路由分析要全量） */
    this.notifications = [];
    /** server→client 请求记录（审批等），spike 一律回 method-not-supported */
    this.serverRequests = [];
    /** @type {Map<string, Set<(params:unknown)=>void>>} */
    this.handlers = new Map();
  }

  /** 处理一行/一条 JSON-RPC 消息（ws 文本帧或 stdio 一行）。 */
  handleLine(line) {
    const trimmed = line.trim();
    if (!trimmed) return;
    let msg;
    try {
      msg = JSON.parse(trimmed);
    } catch {
      return; // 坏行跳过（不致命）
    }
    if (msg && typeof msg === 'object' && msg.method !== undefined && msg.id !== undefined) {
      // server→client 请求（如审批）：记录 + 拒绝（spike turn 不依赖工具/审批）
      this.serverRequests.push({ t: Date.now(), method: msg.method, params: msg.params ?? null });
      this.replyError(msg.id, -32601, `spike client does not support server request: ${msg.method}`);
      return;
    }
    if (msg && typeof msg === 'object' && msg.id !== undefined) {
      const p = this.pending.get(msg.id);
      if (p) {
        this.pending.delete(msg.id);
        if (msg.error) p.reject(new Error(msg.error.message ?? JSON.stringify(msg.error)));
        else p.resolve(msg.result ?? null);
      }
      return;
    }
    if (msg && typeof msg === 'object' && msg.method !== undefined) {
      this.notifications.push({ t: Date.now(), method: msg.method, params: msg.params ?? {} });
      const set = this.handlers.get(msg.method);
      if (set) for (const h of set) h(msg.params ?? {});
    }
  }

  /** @returns {{id:number, send:(m:unknown)=>void}} */
  beginCall(method, params, send) {
    const id = ++this.nextId;
    const promise = new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
    });
    send({ id, method, params });
    return { id, promise };
  }

  replyError(id, code, message) {
    // 由传输层覆写（ws 帧 / stdio 行）
    this.sendRaw?.({ id, error: { code, message } });
  }

  /** 发送原始消息（子类在传输就绪后覆写；未绑定前静默忽略，不该发生）。 */
  sendRaw(_msg) {
    /* 由 connect()/start() 绑定 */
  }

  call(method, params) {
    return this.beginCall(method, params, (m) => this.sendRaw(m)).promise;
  }

  /**
   * 等待出现满足条件的通知（先扫历史记录再等新增）。
   * @param {(n:{t:number,method:string,params:any})=>boolean} pred
   */
  async waitFor(pred, timeoutMs, label = 'notification') {
    const deadline = Date.now() + timeoutMs;
    for (;;) {
      const hit = this.notifications.find(pred);
      if (hit) return hit;
      if (Date.now() > deadline) {
        throw new Error(`timeout ${timeoutMs}ms waiting for ${label}; got methods: ${this.notifications.map((n) => n.method).join(', ') || '(none)'}`);
      }
      await new Promise((r) => setTimeout(r, 100));
    }
  }

  on(method, handler) {
    let set = this.handlers.get(method);
    if (!set) {
      set = new Set();
      this.handlers.set(method, set);
    }
    set.add(handler);
  }
}

/** 经 ws 连接的 app-server 客户端。 */
export class WsAppServerClient extends JsonRpcPeer {
  /** @type {WsConnection|null} */
  conn = null;
  name;

  constructor(name) {
    super();
    this.name = name;
  }

  async connect(port, token) {
    this.conn = await connectWs({ port, token });
    this.conn.onMessage = (text) => this.handleLine(text);
    this.sendRaw = (m) => this.conn?.send(JSON.stringify(m));
  }

  async initialize() {
    return this.call('initialize', { clientInfo: { name: PROTOCOL_CLIENT_NAME, version: CODEX_VERSION } });
  }

  async startThread(cwd) {
    const res = await this.call('thread/start', { cwd });
    const id = res?.thread?.id;
    if (typeof id !== 'string') throw new Error(`thread/start unexpected result: ${JSON.stringify(res).slice(0, 300)}`);
    return id;
  }

  async startTurn(threadId, text) {
    return this.call('turn/start', { threadId, input: [{ type: 'text', text }] });
  }

  async resumeThread(threadId) {
    return this.call('thread/resume', { threadId });
  }

  close() {
    this.conn?.close();
  }

  /** 突然断开（S5 模拟崩溃）。 */
  destroy() {
    this.conn?.destroy();
  }
}

/** 经 stdio spawn 的 app-server 客户端（复刻 paseo 侧"另一个 codex 进程"形态）。 */
export class StdioAppServerClient extends JsonRpcPeer {
  name = 'spike-stdio';
  proc = null;
  stderrLines = [];

  async start(cwd) {
    const { cmd, args } = codexSpawnArgs(['app-server', '--listen', 'stdio://']);
    this.proc = spawn(cmd, args, { cwd, stdio: ['pipe', 'pipe', 'pipe'] });
    this.proc.stderr.setEncoding('utf8');
    this.proc.stderr.on('data', (c) => {
      for (const l of c.split('\n')) if (l.trim()) this.stderrLines.push(l.trim());
    });
    const rl = createInterface({ input: this.proc.stdout, crlfDelay: Infinity });
    rl.on('line', (line) => this.handleLine(line));
    this.sendRaw = (m) => this.proc?.stdin.write(JSON.stringify(m) + '\n');
    const exit = new Promise((_, reject) => {
      this.proc.on('exit', (code) => reject(new Error(`stdio app-server exited: code=${code}`)));
      this.proc.on('error', reject);
    });
    // initialize 即就绪探测（失败与进程退出竞争抛出）
    await Promise.race([this.initialize(), exit]);
  }

  // initialize/startThread/startTurn 复用 WsAppServerClient 的形状：抽到 JsonRpcPeer 更顺，
  // 但两子类各自更直观——这里直接复用基类 call + 少量封装。
  async startThread(cwd) {
    const res = await this.call('thread/start', { cwd });
    const id = res?.thread?.id;
    if (typeof id !== 'string') throw new Error(`thread/start unexpected result: ${JSON.stringify(res).slice(0, 300)}`);
    return id;
  }

  async startTurn(threadId, text) {
    return this.call('turn/start', { threadId, input: [{ type: 'text', text }] });
  }

  async initialize() {
    return this.call('initialize', { clientInfo: { name: PROTOCOL_CLIENT_NAME, version: CODEX_VERSION } });
  }

  kill() {
    if (!this.proc || this.proc.exitCode !== null) return;
    if (process.platform === 'win32') {
      spawn('taskkill', ['/pid', String(this.proc.pid), '/T', '/F']);
    } else {
      this.proc.kill('SIGTERM');
    }
  }
}
