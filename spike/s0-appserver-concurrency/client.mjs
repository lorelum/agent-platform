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

const sleepUnref = (ms) => new Promise((r) => {
  const t = setTimeout(r, ms);
  t.unref?.();
});

/** POSIX：向整个进程组发信号（spawn 侧需 detached: true 使其成为组长）；组不存在时退回单进程信号。 */
function signalPosixTree(proc, signal) {
  try {
    process.kill(-proc.pid, signal);
    return;
  } catch { /* 非组长 / 已退出：退回单进程（覆盖未 detached 的调用方） */ }
  try {
    proc.kill(signal);
  } catch { /* 已退出 */ }
}

/**
 * 杀进程树并等待退出（有界）。
 * win：taskkill /T /F 杀整树（已是强制）；POSIX：进程组 SIGTERM，超时升级组 SIGKILL，
 * 强杀后继续等真正的 exit 事件（再超时 2s 才放行）——避免 npx 父进程退出而 codex
 * 子进程遗留（review F2：SIGTERM 只发 npx 父进程回收不了树）。
 */
export async function stopTree(proc, timeoutMs = 5000) {
  if (!proc || proc.exitCode !== null || proc.signalCode !== null) return;
  const exited = () => new Promise((resolve) => {
    if (proc.exitCode !== null || proc.signalCode !== null) return resolve();
    proc.once('exit', resolve);
  });
  if (process.platform === 'win32') {
    spawn('taskkill', ['/pid', String(proc.pid), '/T', '/F']).on('error', () => { /* taskkill 缺失时由超时兜底 */ });
  } else {
    signalPosixTree(proc, 'SIGTERM');
  }
  await Promise.race([exited(), sleepUnref(timeoutMs)]);
  if (proc.exitCode === null && proc.signalCode === null) {
    if (process.platform === 'win32') {
      spawn('taskkill', ['/pid', String(proc.pid), '/T', '/F']).on('error', () => {});
    } else {
      signalPosixTree(proc, 'SIGKILL');
    }
    await Promise.race([exited(), sleepUnref(2000)]);
  }
}

/**
 * 通知全局单调序号（因果序）：历史事件防误匹配用 seq 严格大于比较，
 * 不用 wall-clock（Date.now() 整毫秒截断下，同毫秒内捕获的 since 会放行
 * 历史事件——实测触发过 3b 匹配到 3a 完成事件的错位，回归用例见
 * assertions.test.mjs）。
 */
let NOTIF_SEQ = 0;
export function currentSeq() {
  return NOTIF_SEQ;
}

/** JSON-RPC 2.0 对端共用逻辑：请求配对 + 通知全量记录（场景分析的数据源）。 */
export class JsonRpcPeer {
  constructor() {
    this.nextId = 0;
    /** @type {Map<number, {resolve:(v:unknown)=>void, reject:(e:Error)=>void, timer:NodeJS.Timeout, method:string}>} */
    this.pending = new Map();
    /** 通知全量记录：{t, method, params}（含未知 method——路由分析要全量） */
    this.notifications = [];
    /** server→client 请求记录（审批等），spike 一律回 method-not-supported */
    this.serverRequests = [];
    /** @type {Map<string, Set<(params:unknown)=>void>>} */
    this.handlers = new Map();
    /** 每个在途 RPC 的超时（防服务端无响应时 harness 永久挂起）；连接关闭另经 failPending 批量拒绝。 */
    this.defaultCallTimeoutMs = Number(process.env.SPIKE_RPC_TIMEOUT_MS ?? 60_000);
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
        clearTimeout(p.timer);
        if (msg.error) p.reject(new Error(`${p.method}: ${msg.error.message ?? JSON.stringify(msg.error)}`));
        else p.resolve(msg.result ?? null);
      }
      return;
    }
    if (msg && typeof msg === 'object' && msg.method !== undefined) {
      this.notifications.push({ seq: ++NOTIF_SEQ, t: Date.now(), method: msg.method, params: msg.params ?? {} });
      const set = this.handlers.get(msg.method);
      if (set) for (const h of set) h(msg.params ?? {});
    }
  }

  /** @returns {{id:number, send:(m:unknown)=>void}} */
  beginCall(method, params, send) {
    const id = ++this.nextId;
    const promise = new Promise((resolve, reject) => {
      const entry = {
        resolve,
        reject,
        method,
        timer: setTimeout(() => {
          this.pending.delete(id);
          reject(new Error(`RPC timeout ${this.defaultCallTimeoutMs}ms: ${method} (id=${id}, peer=${this.name ?? '?'})`));
        }, this.defaultCallTimeoutMs),
      };
      entry.timer.unref?.(); // 不让在途超时计时器独自拖住进程
      this.pending.set(id, entry);
    });
    send({ id, method, params });
    return { id, promise };
  }

  /** 连接 / 进程失效时批量拒绝所有在途 RPC（fail-fast，防挂起）。 */
  failPending(reason) {
    for (const [id, p] of this.pending) {
      clearTimeout(p.timer);
      p.reject(new Error(`peer unavailable (${reason}): method=${p.method} id=${id}`));
    }
    this.pending.clear();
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
    this.conn.onClose = () => this.failPending('ws connection closed');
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

  /**
   * 发起 turn 并做 fail-closed 校验：响应必须携带 string turn.id。
   * 协议形状漂移（0.144→0.153.4 已发生过 turn 载荷变更）时直接 FAIL，
   * 绝不静默降级——否则 waitTurnEnd* 的 turn-id 归属失效，会退化成
   * "匹配同 thread 任意 turn 的完成事件"产生假绿（review 四轮 F1，回归用例见
   * assertions.test.mjs）。
   */
  async startTurn(threadId, text) {
    const res = await this.call('turn/start', { threadId, input: [{ type: 'text', text }] });
    const turnId = res?.turn?.id;
    if (typeof turnId !== 'string') {
      throw new Error(`turn/start missing turn.id: ${JSON.stringify(res).slice(0, 300)}`);
    }
    return res;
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
    // POSIX 下 detached 使子进程成为进程组组长，stopTree 用负 PID 组信号回收整树
    // （win 不 detached：语义不同——开新控制台，回收靠 taskkill /T）
    this.proc = spawn(cmd, args, { cwd, stdio: ['pipe', 'pipe', 'pipe'], detached: process.platform !== 'win32' });
    this.proc.stderr.setEncoding('utf8');
    this.proc.stderr.on('data', (c) => {
      for (const l of c.split('\n')) if (l.trim()) this.stderrLines.push(l.trim());
    });
    const rl = createInterface({ input: this.proc.stdout, crlfDelay: Infinity });
    rl.on('line', (line) => this.handleLine(line));
    this.sendRaw = (m) => this.proc?.stdin.write(JSON.stringify(m) + '\n');
    this.proc.on('exit', () => this.failPending('stdio app-server exited'));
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

  /** 与 WsAppServerClient.startTurn 同款 fail-closed 校验（缺 turn.id 即 FAIL，见其注释）。 */
  async startTurn(threadId, text) {
    const res = await this.call('turn/start', { threadId, input: [{ type: 'text', text }] });
    const turnId = res?.turn?.id;
    if (typeof turnId !== 'string') {
      throw new Error(`turn/start missing turn.id: ${JSON.stringify(res).slice(0, 300)}`);
    }
    return res;
  }

  async initialize() {
    return this.call('initialize', { clientInfo: { name: PROTOCOL_CLIENT_NAME, version: CODEX_VERSION } });
  }

  /** 有界等待退出（stopTree）：超时强制杀树，调用方 await 即可确认进程已回收。 */
  kill(timeoutMs = 5000) {
    return stopTree(this.proc, timeoutMs);
  }
}

/**
 * 等某 thread 的 turn 终态（completed/failed）——按 seq 与 turn id 双重归属：
 * - `sinceSeq` 之前已收到的历史事件一律不匹配（seq 严格大于；用 currentSeq() 在
 *   发起动作前捕获，杜绝同毫秒 wall-clock 误匹配）；
 * - 给 `turnId` 时只认该 turn 的终态——别的 turn（含同 thread 前序/并发 turn）
 *   的完成事件不再能冒名顶替（实测触发过：S4 等到自己 turn 之前匹配到了仍在
 *   运行的前序 turn 的完成事件）。
 * @param {{name:string, notifications:{seq:number,t:number,method:string,params:any}[]}} peers
 * @param {string} threadId
 * @param {number} sinceSeq currentSeq() 捕获值
 * @param {string} label
 * @param {number} [timeoutMs]
 * @param {string} turnId 期望的 turn id（必填，startTurn 响应的 turn.id——缺省即抛错，
 *   杜绝"匹配任意 turn 终态"的静默降级，review 四轮 F1）
 */
export async function waitTurnEndAny(peers, threadId, sinceSeq, label, timeoutMs = Number(process.env.SPIKE_TURN_TIMEOUT_MS ?? 180_000), turnId) {
  if (typeof turnId !== 'string') {
    throw new Error(`${label}: waitTurnEndAny requires a string turnId（got ${JSON.stringify(turnId)}）——不提供 turn id 会退化为匹配任意 turn 终态`);
  }
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    for (const peer of peers) {
      const hit = peer.notifications.find(
        (n) =>
          n.seq > sinceSeq &&
          (n.method === 'turn/completed' || n.method === 'turn/failed') &&
          n.params?.threadId === threadId &&
          n.params?.turn?.id === turnId,
      );
      if (hit) {
        if (hit.method === 'turn/failed') {
          throw new Error(`${label} turn/failed: ${JSON.stringify(hit.params).slice(0, 300)}`);
        }
        return { peer, hit };
      }
    }
    if (Date.now() > deadline) {
      const seen = peers.map((p) => `${p.name}:${p.notifications.length}条`).join(' ');
      throw new Error(`timeout ${timeoutMs}ms waiting ${label} turn end (turnId=${turnId}; 通知: ${seen})`);
    }
    await new Promise((r) => setTimeout(r, 100));
  }
}

export const waitTurnEnd = (peer, threadId, sinceSeq, label, timeoutMs, turnId) =>
  waitTurnEndAny([peer], threadId, sinceSeq, label, timeoutMs, turnId);
