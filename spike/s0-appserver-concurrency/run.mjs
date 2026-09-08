/**
 * S0 spike 主脚本：codex app-server 多客户端并发复用验证（issue #63）
 *
 * 本地复刻 worker 拓扑（deploy/baseline/supervisord.conf）：
 *   常驻实例 = ws 监听 + capability-token 鉴权（token 文件，运行时随机生成）
 *   stdio 实例 = 独立 codex 进程（复刻 paseo 侧形态）
 *   多个 ws 客户端 = 复刻"电脑端 + agent-runtime"并发接入
 *
 * 六场景（结论见 README）：
 *   S1 异 thread 并行   S2 事件路由   S3 同 thread 双端
 *   S4 共享目录并发写   S5 客户端断线  S6 鉴权握手
 *
 * PASS 语义 = 断言级：场景回调里对关键预期（路由隔离、注入语义、rollout
 * 完整性、断线续跑、鉴权拒绝）做硬断言，不满足即 throw → FAIL（review F1）。
 * 断言纯函数与正反向用例见 assertions.mjs / assertions.test.mjs。
 *
 * 运行：node spike/s0-appserver-concurrency/run.mjs
 * 前置：node ≥ 22；~/.codex 已配置可用模型（真实 turn，最小输入，总量 ≤ 10）。
 * 产物：stdout 报告 + 临时目录内完整 JSON 明细（路径随报告打印，不落仓库）。
 */
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import crypto from 'node:crypto';
import { spawn } from 'node:child_process';
import { WsUpgradeError, connectWs } from './ws.mjs';
import {
  WsAppServerClient,
  StdioAppServerClient,
  codexSpawnArgs,
  CODEX_VERSION,
  currentSeq,
  stopTree,
  waitTurnEnd,
  waitTurnEndAny,
} from './client.mjs';
import {
  classifyForeignEvents,
  intervalsOverlap,
  verifyRollouts,
} from './assertions.mjs';

const PORT = Number(process.env.SPIKE_PORT ?? 4587);
const TURN_TIMEOUT = Number(process.env.SPIKE_TURN_TIMEOUT_MS ?? 180_000);
const BOOT_TIMEOUT = 90_000;

// ---------- 小工具 ----------

const results = [];
/** 全部 JSON-RPC 对端（含 stdio 实例）——报告原始通知的数据源。 */
const allPeers = [];
/** 记录一个场景；fn 抛错 = FAIL（错误信息入记录），正常返回 = PASS。 */
async function scenario(id, title, fn) {
  const rec = { id, title, status: 'FAIL', notes: [], error: null };
  results.push(rec);
  const note = (s) => rec.notes.push(s);
  console.log(`\n=== ${id} ${title} ===`);
  try {
    await fn({ note });
    rec.status = 'PASS';
    console.log(`--- ${id} PASS`);
  } catch (err) {
    rec.error = err instanceof Error ? `${err.name}: ${err.message}` : String(err);
    console.log(`--- ${id} FAIL: ${rec.error}`);
  }
  for (const n of rec.notes) console.log(`    · ${n}`);
}

function httpGetStatus(port, reqPath) {
  return new Promise((resolve, reject) => {
    const req = http.get({ host: '127.0.0.1', port, path: reqPath, timeout: 3000 }, (res) => {
      res.resume();
      res.on('end', () => resolve(res.statusCode ?? 0));
    });
    req.on('timeout', () => { req.destroy(); reject(new Error('http timeout')); });
    req.on('error', reject);
  });
}

async function waitReady(port) {
  const deadline = Date.now() + BOOT_TIMEOUT;
  for (;;) {
    try {
      const code = await httpGetStatus(port, '/readyz');
      if (code === 200) return;
    } catch { /* 未就绪，继续轮询 */ }
    if (Date.now() > deadline) throw new Error(`resident app-server not ready in ${BOOT_TIMEOUT}ms`);
    await new Promise((r) => setTimeout(r, 400));
  }
}

/** ~/.codex 快照：sessions 递归 + 顶层文件（S4 并发写观察的数据源）。 */
function snapshotCodexHome() {
  const home = path.join(os.homedir(), '.codex');
  const files = new Map();
  const walk = (dir, rel) => {
    let entries;
    try {
      entries = fs.readdirSync(dir, { withFileTypes: true });
    } catch {
      return;
    }
    for (const e of entries) {
      const p = path.join(dir, e.name);
      const r = rel ? `${rel}/${e.name}` : e.name;
      if (e.isDirectory()) walk(p, r);
      else {
        try {
          const st = fs.statSync(p);
          files.set(r, { mtimeMs: Math.round(st.mtimeMs), size: st.size });
        } catch { /* 竞态删除，跳过 */ }
      }
    }
  };
  const sessions = path.join(home, 'sessions');
  if (fs.existsSync(sessions)) walk(sessions, 'sessions');
  try {
    for (const e of fs.readdirSync(home, { withFileTypes: true })) {
      if (e.isFile()) {
        const st = fs.statSync(path.join(home, e.name));
        files.set(e.name, { mtimeMs: Math.round(st.mtimeMs), size: st.size });
      }
    }
  } catch { /* home 不可读时只有 sessions 数据 */ }
  return files;
}

/** 新增/变更文件（S4 结束时对比）。 */
function diffSnapshot(before, after) {
  const added = [];
  const changed = [];
  for (const [k, v] of after) {
    const b = before.get(k);
    if (!b) added.push(k);
    else if (b.mtimeMs !== v.mtimeMs || b.size !== v.size) changed.push(k);
  }
  return { added, changed };
}

/** allSettled 后首个失败即抛（无悬挂 Promise，防 unhandledRejection 崩进程）。 */
async function settleAll(promises) {
  const rs = await Promise.allSettled(promises);
  for (const r of rs) if (r.status === 'rejected') throw r.reason;
  return rs.map((r) => r.value);
}

/** 聚合某 thread 的 agentMessage 增量（跨场景核对话串扰）。 */
function agentText(peer, threadId) {
  return peer.notifications
    .filter((n) => n.method === 'item/agentMessage/delta' && n.params?.threadId === threadId)
    .map((n) => n.params?.delta ?? '')
    .join('');
}

const shortId = (id) => `${id.slice(0, 8)}…${id.slice(-4)}`;

function randTag(prefix) {
  return `${prefix}-${crypto.randomBytes(3).toString('hex')}`;
}

// ---------- 主流程 ----------

const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'codex-s0-'));
const token = crypto.randomBytes(24).toString('hex');
const tokenFile = path.join(tmp, 'ws-token');
fs.writeFileSync(tokenFile, token + '\n');

/** 常驻实例日志（stdout+stderr 合流，S4 扫描锁冲突用）。 */
const residentLog = [];
let resident = null;
const clients = [];

async function spawnResident() {
  const { cmd, args } = codexSpawnArgs([
    'app-server',
    '--listen', `ws://127.0.0.1:${PORT}`,
    '--ws-auth', 'capability-token',
    '--ws-token-file', tokenFile,
  ]);
  // POSIX 下 detached 成为进程组组长，收尾 stopTree 用组信号回收整树（win 靠 taskkill /T）
  resident = spawn(cmd, args, { cwd: tmp, stdio: ['ignore', 'pipe', 'pipe'], detached: process.platform !== 'win32' });
  const collect = (c) => c.setEncoding('utf8').on('data', (d) => {
    for (const l of d.split('\n')) if (l.trim()) residentLog.push(l.trim().slice(0, 500));
  });
  collect(resident.stdout);
  collect(resident.stderr);
  resident.on('exit', (code) => residentLog.push(`[exit code=${code}]`));
  await waitReady(PORT);
}

async function newClient(name) {
  const c = new WsAppServerClient(name);
  // 先登记再连接（review F3）：connect/initialize 失败时连接也在统一清理表里，由收尾 close
  clients.push(c);
  allPeers.push(c);
  try {
    await c.connect(PORT, token);
    await c.initialize();
  } catch (err) {
    try { c.close(); } catch { /* 连接未建立 */ }
    throw err;
  }
  return c;
}

async function main() {
  console.log(`spike tmpdir: ${tmp}`);
  console.log(`codex version: @openai/codex@${CODEX_VERSION} (npx pinned)`);
  const homeBefore = snapshotCodexHome();

  await spawnResident();
  console.log(`resident app-server ready on 127.0.0.1:${PORT}`);

  // ---------- S6 鉴权握手（先跑：无 token/错 token 拒绝；正确 token 的连接即客户端 A） ----------
  let clientA;
  await scenario('S6', '鉴权握手（无 token / 错 token 拒绝，token 文件 + Bearer 通过）', async ({ note }) => {
    // 无 token：预期升级被拒，HTTP 401（README S6 结论）
    try {
      await connectWs({ port: PORT });
      throw new Error('no-token connection was accepted');
    } catch (err) {
      if (!(err instanceof WsUpgradeError)) throw err;
      if (err.statusCode !== 401) throw new Error(`无 token 预期 HTTP 401，实际 ${err.statusCode}`);
      note(`无 token → HTTP ${err.statusCode}（符合预期）`);
    }
    // 错 token：预期拒绝，HTTP 401
    try {
      await connectWs({ port: PORT, token: `wrong-${crypto.randomBytes(8).toString('hex')}` });
      throw new Error('wrong-token connection was accepted');
    } catch (err) {
      if (!(err instanceof WsUpgradeError)) throw err;
      if (err.statusCode !== 401) throw new Error(`错 token 预期 HTTP 401，实际 ${err.statusCode}`);
      note(`错 token → HTTP ${err.statusCode}（符合预期）`);
    }
    // 正确 token：升级 + initialize 成功；该连接保留为客户端 A（后续场景复用）
    clientA = new WsAppServerClient('spike-A');
    clients.push(clientA);
    allPeers.push(clientA);
    try {
      await clientA.connect(PORT, token);
      await clientA.initialize();
    } catch (err) {
      try { clientA.close(); } catch { /* 连接未建立 */ }
      clientA = null;
      throw err;
    }
    note('正确 token → 升级 + initialize 成功（保留为客户端 A）');
  });
  if (!clientA) {
    console.log('\nS6 失败导致无可用连接，终止后续场景');
    return;
  }

  // ---------- S1 异 thread 并行 + S2 事件路由（同一次并发 turn 取证） ----------
  let threadA = null;
  let threadB = null;
  let s1Start = 0;
  await scenario('S1', '异 thread 并行：两 ws 客户端并发 thread/start + turn/start', async ({ note }) => {
    const clientB = await newClient('spike-B');
    const tagA = randTag('S1A');
    const tagB = randTag('S1B');
    threadA = await clientA.startThread(tmp);
    threadB = await clientB.startThread(tmp);
    note(`threadA=${shortId(threadA)} threadB=${shortId(threadB)}（uuidv7 同毫秒前缀相同，以尾号区分）`);

    s1Start = Date.now();
    const s1Seq = currentSeq(); // 历史事件防误匹配用 seq（因果序），不用 wall-clock（同毫秒截断会放行历史事件）
    const [endA, endB] = await settleAll([
      clientA.startTurn(threadA, `Reply with exactly this token and nothing else: ${tagA}`)
        .then((res) => waitTurnEnd(clientA, threadA, s1Seq, 'A', undefined, res?.turn?.id ?? undefined).then((r) => r.hit)),
      clientB.startTurn(threadB, `Reply with exactly this token and nothing else: ${tagB}`)
        .then((res) => waitTurnEnd(clientB, threadB, s1Seq, 'B', undefined, res?.turn?.id ?? undefined).then((r) => r.hit)),
    ]);

    const textA = agentText(clientA, threadA);
    const textB = agentText(clientB, threadB);
    note(`A 收到回复含 ${tagA}: ${textA.includes(tagA)}；B 收到回复含 ${tagB}: ${textB.includes(tagB)}`);

    // 并行性：两 turn 生命周期区间必须重叠（同进程内真并发）
    const aStart = clientA.notifications.find((n) => n.method === 'turn/started' && n.params?.threadId === threadA)?.t ?? s1Start;
    const aEnd = endA.t;
    const bStart = clientB.notifications.find((n) => n.method === 'turn/started' && n.params?.threadId === threadB)?.t ?? s1Start;
    const bEnd = endB.t;
    const overlap = intervalsOverlap({ start: aStart, end: aEnd }, { start: bStart, end: bEnd });
    note(`turn 区间 A=[${aStart - s1Start},${aEnd - s1Start}]ms B=[${bStart - s1Start},${bEnd - s1Start}]ms 重叠=${overlap}`);
    if (!textA.includes(tagA)) throw new Error(`A 未收到自己的回复（text=${textA.slice(0, 120)}）`);
    if (!textB.includes(tagB)) throw new Error(`B 未收到自己的回复（text=${textB.slice(0, 120)}）`);
    if (!overlap) throw new Error('两 turn 时间区间无重叠，未观察到并行');
  });

  await scenario('S2', '事件路由：一方的 turn 事件是否泄漏给另一方（广播白名单分类）', async ({ note }) => {
    const clientB = clients.find((c) => c.name === 'spike-B');
    if (!clientB || !threadA || !threadB) throw new Error('依赖 S1 数据（threadA/threadB/B 客户端）');
    // B 的通知里找 A 的 thread 事件，按「合法广播 / 非预期泄漏」分类（assertions.mjs）
    const toB = classifyForeignEvents(clientB.notifications, threadA);
    const toA = classifyForeignEvents(clientA.notifications, threadB);
    const methods = (arr) => [...new Set(arr.map((n) => n.method))].join(',') || '(无)';
    note(`B 收到 threadA 事件：广播 ${toB.broadcast.length} 条（${methods(toB.broadcast)}），非预期泄漏 ${toB.leaked.length} 条（${methods(toB.leaked)}）`);
    note(`A 收到 threadB 事件：广播 ${toA.broadcast.length} 条，非预期泄漏 ${toA.leaked.length} 条（${methods(toA.leaked)}）`);
    // 断言（README 路由模型）：item/*、turn/* 等会话事件只送达 thread 的附着连接
    if (toB.leaked.length > 0) throw new Error(`threadA 会话事件泄漏给 B：${methods(toB.leaked)} 共 ${toB.leaked.length} 条`);
    if (toA.leaked.length > 0) throw new Error(`threadB 会话事件泄漏给 A：${methods(toA.leaked)} 共 ${toA.leaked.length} 条`);
    // 断言广播通道确实工作（B 先于 threadA 建立、A 先于 threadB 建立，各自应收到对方 thread/started）
    if (toB.broadcast.length === 0) throw new Error('B 未收到 threadA 的任何广播事件（thread/started 应广播到所有连接）');
    if (toA.broadcast.length === 0) throw new Error('A 未收到 threadB 的任何广播事件（thread/started 应广播到所有连接）');
    note('会话事件按附着连接隔离，生命周期/账户类通知按广播到达——与 README 路由模型一致');
    // 全量通知分类快照（含非 thread 通知，判断是否有进程级广播）
    const methodCounts = {};
    for (const c of clients) for (const n of c.notifications) methodCounts[n.method] = (methodCounts[n.method] ?? 0) + 1;
    note(`通知 method 分布=${JSON.stringify(methodCounts)}`);
  });

  // ---------- S3 同 thread 双端 ----------
  await scenario('S3', '同 thread 双端：B 操作 A 的 thread（idle 后 + 运行中 + resume）', async ({ note }) => {
    const clientB = clients.find((c) => c.name === 'spike-B');
    if (!clientB || !threadA) throw new Error('依赖 S1 数据');

    // 3a. A 的 thread 空闲时，B 直接 turn/start —— 断言：被接受；事件只落附着方 A；B 零会话事件
    const tag3a = randTag('S3a');
    const s3a = currentSeq();
    const res3a = await clientB.startTurn(threadA, `Reply with exactly this token and nothing else: ${tag3a}`); // 被拒绝即 FAIL（0.153.4 实测为接受）
    const { peer } = await waitTurnEndAny([clientA, clientB], threadA, s3a, 'S3a', undefined, res3a?.turn?.id ?? undefined);
    const txtA3a = agentText(clientA, threadA);
    const txtB3a = agentText(clientB, threadA);
    note(`3a B turn/start 被接受；终态通知落在 ${peer.name}；A 增量 ${txtA3a.length} 字符（含标记=${txtA3a.includes(tag3a)}——回显为观察项）；B 增量 ${txtB3a.length} 字符`);
    if (peer !== clientA) throw new Error(`3a 终态通知落在 ${peer.name}，预期附着方 spike-A（turn/start 不附着，事件只给 thread/start|resume 的附着连接）`);
    if (txtA3a.length === 0) throw new Error('3a A（thread 创建者）未收到任何回复增量');
    if (txtB3a.length > 0) throw new Error(`3a B 不应收到该 thread 的增量（未附着），实际 ${txtB3a.length} 字符`);

    // 3b. A 的 turn 运行中，B 再 turn/start 同 thread —— 断言（确定性，不依赖模型回显）：
    //   ① B 响应与 A 运行中同一 turn id（注入语义）；② 双方输入均作为 userMessage 记录进该 turn；
    //   ③ 未附着的 B 收不到该 thread 的 item/*；④ 按该 turn id 等到完成终态
    const tag3bA = randTag('S3bA');
    const tag3bB = randTag('S3bB');
    const s3b = currentSeq();
    let aRunningTurnId = null;
    let bTurnId = null;
    await settleAll([
      clientA.startTurn(threadA, `Count from 1 to 20, one number per line, then the token ${tag3bA}. Nothing else.`).catch(() => {}),
      (async () => {
        const started = await clientA.waitFor((n) => n.seq > s3b && n.method === 'turn/started' && n.params?.threadId === threadA, TURN_TIMEOUT, 'S3b A turn/started');
        aRunningTurnId = started.params?.turn?.id ?? null;
        const res = await clientB.startTurn(threadA, `Reply with exactly this token and nothing else: ${tag3bB}`); // 拒绝 / 排队语义都会 FAIL
        bTurnId = res?.turn?.id ?? null;
        await waitTurnEndAny([clientA, clientB], threadA, s3b, 'S3b', undefined, aRunningTurnId ?? undefined);
      })(),
    ]);
    if (!aRunningTurnId) throw new Error('3b 未取到 A 运行中 turn 的 id');
    if (bTurnId !== aRunningTurnId) {
      throw new Error(`3b B turn/start 返回不同 turn id（B=${bTurnId ? bTurnId.slice(-4) : '(无)'} vs A 运行中=${aRunningTurnId.slice(-4)}）——注入语义漂移（不再是"同 turn 注入"）`);
    }
    const userMsgText = (n) => (n.params?.item?.content ?? []).map((c) => c?.text ?? '').join('') || (n.params?.item?.text ?? '');
    const isUserMsgInTurn = (n, tag) =>
      n.seq > s3b && n.method === 'item/completed' && n.params?.item?.type === 'userMessage' &&
      n.params?.threadId === threadA && n.params?.turnId === aRunningTurnId && userMsgText(n).includes(tag);
    const ownMsg = clientA.notifications.find((n) => isUserMsgInTurn(n, tag3bA));
    const injectedMsg = clientA.notifications.find((n) => isUserMsgInTurn(n, tag3bB));
    const bItems3b = clientB.notifications.filter((n) => String(n.method ?? '').startsWith('item/') && n.params?.threadId === threadA).length;
    const txtA3b = agentText(clientA, threadA);
    note(`3b 同一 turn（尾号 ${aRunningTurnId.slice(-4)}）：A 输入已记录=${!!ownMsg}，B 注入已记录=${!!injectedMsg}；A 聚合 ${txtA3b.length} 字符（含自身标记=${txtA3b.includes(tag3bA)}、含 B 注入标记=${txtA3b.includes(tag3bB)}——回显为观察项）；B 收到该 thread 的 item/* 数=${bItems3b}`);
    if (!ownMsg) throw new Error('3b A 的输入未作为 userMessage 记录进运行中 turn');
    if (!injectedMsg) throw new Error('3b B 的输入未注入运行中 turn（未见同 turnId 的 userMessage item）');
    if (bItems3b !== 0) throw new Error(`3b B 未附着却收到 ${bItems3b} 条 threadA 的 item/* 事件`);
    note(`3b 后 A 收到 threadA 的 turn/completed 数=${clientA.notifications.filter((n) => n.method === 'turn/completed' && n.params?.threadId === threadA).length}`);

    // 3c. B 以 thread/resume 重入 —— 断言：resume 成功；此后 A 的 turn 两端双收（按 seq 窗口的增量到达数）
    const res = await clientB.resumeThread(threadA); // 失败即 FAIL（会话恢复基石，不允许降级为 note）
    note(`3c B thread/resume 成功：status=${JSON.stringify(res?.thread?.status)}`);
    const tag3c = randTag('S3c');
    const s3c = currentSeq();
    const res3c = await clientA.startTurn(threadA, `Reply with exactly this token and nothing else: ${tag3c}`);
    await waitTurnEnd(clientA, threadA, s3c, 'S3c', undefined, res3c?.turn?.id ?? undefined);
    const aDeltas3c = clientA.notifications.filter((n) => n.seq > s3c && n.method === 'item/agentMessage/delta' && n.params?.threadId === threadA).length;
    const bDeltas3c = clientB.notifications.filter((n) => n.seq > s3c && n.method === 'item/agentMessage/delta' && n.params?.threadId === threadA).length;
    const bGot3c = agentText(clientB, threadA).includes(tag3c);
    note(`3c resume 后 A 再起 turn：A 增量 ${aDeltas3c} 条、B 增量 ${bDeltas3c} 条（B 含标记=${bGot3c}——回显为观察项）（thread/resume 加入附着集合，事件双收）`);
    if (aDeltas3c === 0) throw new Error('3c A 未收到自己 turn 的增量');
    if (bDeltas3c === 0) throw new Error('3c B（thread/resume 附着）未同步收到增量——resume 附着语义与 README 结论不符');
  });

  // ---------- S4 共享目录并发写（ws 常驻 + stdio 实例同时跑 turn） ----------
  await scenario('S4', '共享目录并发写：ws turn 与 stdio 实例 turn 同时进行', async ({ note }) => {
    const tagW = randTag('S4w');
    const tagS = randTag('S4s');
    const stdio = new StdioAppServerClient();
    allPeers.push(stdio); // 先登记（review F3）：start 失败也能在报告中看到 stdio 侧记录
    try {
      await stdio.start(tmp); // 在 try 内（review F3）：spawn 成功但 initialize 失败时 finally 兜底 kill
      const threadS = await stdio.startThread(tmp);
      note(`stdio 实例 thread=${shortId(threadS)}（独立 codex 进程）`);
      const s4 = currentSeq();
      const mid = snapshotCodexHome();
      await settleAll([
        (async () => {
          const res = await clientA.startTurn(threadA, `Reply with exactly this token and nothing else: ${tagW}`);
          await waitTurnEnd(clientA, threadA, s4, 'S4-ws', undefined, res?.turn?.id ?? undefined);
        })(),
        (async () => {
          const res = await stdio.startTurn(threadS, `Reply with exactly this token and nothing else: ${tagS}`);
          await waitTurnEnd(stdio, threadS, s4, 'S4-stdio', undefined, res?.turn?.id ?? undefined);
        })(),
      ]);
      const wText = agentText(clientA, threadA);
      const sText = agentText(stdio, threadS);
      const wOk = wText.includes(tagW);
      const sOk = sText.includes(tagS);
      note(`两个进程的 turn 均正常完成（ws 含标记=${wOk}，stdio 含标记=${sOk}；内容交叉：ws 含 stdio 标记=${wText.includes(tagS)}、stdio 含 ws 标记=${sText.includes(tagW)}）`);
      if (!wOk) throw new Error('S4 ws 侧 turn 回复缺失（标记未出现在 A 的增量聚合）');
      if (!sOk) throw new Error('S4 stdio 侧 turn 回复缺失（标记未出现在 stdio 的增量聚合）');
      if (wText.includes(tagS) || sText.includes(tagW)) throw new Error('S4 两侧会话内容交叉（隔离破坏）');

      // 等落盘稳定后对比快照
      await new Promise((r) => setTimeout(r, 1500));
      const after = snapshotCodexHome();
      const home = path.join(os.homedir(), '.codex');
      const midDiff = diffSnapshot(mid, after);
      note(`sessions 新增文件 ${midDiff.added.length} 个，变更 ${midDiff.changed.length} 个`);
      for (const f of midDiff.added.slice(0, 10)) note(`  + ${f}`);

      // 断言（verifyRollouts，assertions.mjs——harness 与 node --test 用例走同一函数）：
      //   ① S4 窗口（added + changed）全部 *.jsonl 逐行可解析；
      //   ② rollout 按 thread 隔离（任一候选文件不得含多个 thread 的内容）；
      //   ③ 两个目标 thread 的 rollout 在校验内部**显式重读最终内容**做全文解析——
      //      不依赖候选阶段的文本快照（三轮 review 焦点；对抗用例见 assertions.test.mjs）。
      // 候选集 = 开跑以来新增 ∪ S4 窗口（新增 + 变更），reads 均发生在回合结束 + 落盘等待之后。
      const s4WindowRels = [...midDiff.added, ...midDiff.changed];
      const candidateRels = [...new Set([...diffSnapshot(homeBefore, mid).added, ...s4WindowRels])];
      const readText = (rel) => fs.readFileSync(path.join(home, rel), 'utf8');
      const { byThread, s4JsonlParsed, s4JsonlTotal } = verifyRollouts({
        readText,
        candidateRels,
        s4WindowRels,
        threadIds: [threadA, threadS],
      });
      const relA = byThread.get(threadA);
      const relS = byThread.get(threadS);
      note(`S4 窗口 *.jsonl ${s4JsonlParsed}/${s4JsonlTotal} 个全部可解析`);
      note(`threadA → ${path.basename(relA).slice(0, 40)}…；threadS → ${path.basename(relS).slice(0, 40)}…（隔离 + 最终全文校验通过）`);

      // 断言：服务器/实例日志无锁冲突迹象（fail-closed：命中即 FAIL 转人工复核）
      const lockHints = [...residentLog, ...stdio.stderrLines].filter((l) => /lock|busy|EAGAIN|poison|corrupt/i.test(l)).slice(0, 5);
      note(`日志锁冲突迹象：${lockHints.length === 0 ? '无' : lockHints.join(' | ').slice(0, 300)}`);
      if (lockHints.length > 0) throw new Error(`日志出现锁冲突迹象（人工复核）：${lockHints[0]}`);
    } finally {
      await stdio.kill(); // 有界等待退出（review F3/F4）
    }
  });

  // ---------- S5 客户端断线影响 ----------
  await scenario('S5', '客户端断线：A 中途崩溃，B 与常驻实例是否受影响', async ({ note }) => {
    const clientB = clients.find((c) => c.name === 'spike-B');
    if (!clientB || !threadA || !threadB) throw new Error('依赖 S1 数据');
    const clientC = await newClient('spike-C');
    const tag5a = randTag('S5a');
    const tag5b = randTag('S5b');
    const s5 = currentSeq();

    // A 起一个较长 turn，turn/started 后立刻突然断开（不发 close 帧，模拟崩溃）
    const res5a = await clientA.startTurn(threadA, `Count from 1 to 20, one number per line, then the token ${tag5a}. Nothing else.`);
    const turnId5 = res5a?.turn?.id ?? undefined;
    await clientA.waitFor((n) => n.seq > s5 && n.method === 'turn/started' && n.params?.threadId === threadA, TURN_TIMEOUT, 'S5 A turn/started');
    clientA.destroy();
    note('A 在 turn 运行中突然断开（TCP 直毁，不发 close 帧）');

    // B 立即以 thread/resume 重入 A 的 thread —— 断言：resume 成功 + 按 turn id 收到该 turn 的终态
    // （S5 的核心命题「断线不中止服务端 turn」不允许降级为 note：resume 失败 / 无终态即 FAIL）
    const res = await clientB.resumeThread(threadA);
    note(`B thread/resume A 的 thread 成功：${JSON.stringify(res).slice(0, 160)}`);
    const { hit } = await waitTurnEnd(clientB, threadA, s5, 'S5-resumed-threadA', 90_000, turnId5);
    note(`resume 后 B 收到 threadA 的 ${hit.method}（turn 尾号 ${turnId5 ? turnId5.slice(-4) : '?'}）——断线客户端的 turn 在服务端继续运行并转发给了重入方`);

    // B 自己的 turn 不受影响
    const res5b = await clientB.startTurn(threadB, `Reply with exactly this token and nothing else: ${tag5b}`);
    await waitTurnEnd(clientB, threadB, s5, 'S5-B', undefined, res5b?.turn?.id ?? undefined);
    const bOwnText = agentText(clientB, threadB);
    note(`断线后 B 自己的 turn 正常完成（增量 ${bOwnText.length} 字符，含标记=${bOwnText.includes(tag5b)}——回显为观察项）`);
    if (bOwnText.length === 0) throw new Error('S5 断线后 B 自己的 turn 无任何回复增量');

    // 常驻实例健康：新客户端（S5 开头已 initialize）可用 + readyz + 进程存活
    const readyz = await httpGetStatus(PORT, '/readyz');
    note(`新客户端 C initialize 正常，readyz=${readyz}，resident 存活=${resident?.exitCode === null}`);
    if (readyz !== 200 || resident?.exitCode !== null) throw new Error('常驻实例在客户端崩溃后不健康');
  });

  // ---------- 收尾 ----------
  const homeAfterAll = snapshotCodexHome();
  const totalDiff = diffSnapshot(homeBefore, homeAfterAll);
  console.log(`\n~/.codex 全程变化：新增 ${totalDiff.added.length}，变更 ${totalDiff.changed.length}（明细见 JSON 报告）`);

  console.log('\n================ S0 spike 报告 ================');
  for (const r of results) console.log(`${r.status.padEnd(4)} ${r.id}  ${r.title}`);
  const failed = results.filter((r) => r.status === 'FAIL');

  const reportPath = path.join(tmp, 'report.json');
  fs.writeFileSync(reportPath, JSON.stringify({
    meta: { codexVersion: CODEX_VERSION, port: PORT, tmpdir: tmp, ts: new Date().toISOString() },
    results,
    notifications: Object.fromEntries(
      allPeers.map((p) => [
        p.name,
        p.notifications.map((n) => ({ t: n.t, method: n.method, params: JSON.stringify(n.params).slice(0, 400) })),
      ]),
    ),
    serverRequests: Object.fromEntries(allPeers.map((p) => [p.name, p.serverRequests])),
    residentLogTail: residentLog.slice(-50),
  }, null, 2));
  console.log(`\n完整明细: ${reportPath}`);
  if (failed.length > 0) process.exitCode = 1;
}

main()
  .catch((err) => {
    console.error('\nspike 运行异常终止:', err);
    process.exitCode = 1;
  })
  .finally(async () => {
    for (const c of clients) { try { c.close(); } catch { /* 已关 */ } }
    await stopTree(resident); // 有界等待 resident 退出（端口释放，便于复跑）
    // 临时目录保留（含 report.json 供复盘），随系统清理；不落仓库
  });
