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
import { WsAppServerClient, StdioAppServerClient, codexSpawnArgs, CODEX_VERSION } from './client.mjs';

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

/** 等 turn 终态（completed/failed）：只认 since 之后的通知（防历史事件误匹配）。 */
async function waitTurnEndAny(peers, threadId, since, label, timeoutMs = TURN_TIMEOUT) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    for (const peer of peers) {
      const hit = peer.notifications.find(
        (n) =>
          n.t >= since &&
          (n.method === 'turn/completed' || n.method === 'turn/failed') &&
          n.params?.threadId === threadId,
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
      throw new Error(`timeout ${timeoutMs}ms waiting ${label} turn end (通知: ${seen})`);
    }
    await new Promise((r) => setTimeout(r, 100));
  }
}

const waitTurnEnd = (peer, threadId, label, since = 0, timeoutMs = TURN_TIMEOUT) =>
  waitTurnEndAny([peer], threadId, since, label, timeoutMs);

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

function killTree(child) {
  if (!child || child.exitCode !== null) return;
  if (process.platform === 'win32') {
    spawn('taskkill', ['/pid', String(child.pid), '/T', '/F']);
  } else {
    try { child.kill('SIGTERM'); } catch { /* 已退出 */ }
  }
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
  resident = spawn(cmd, args, { cwd: tmp, stdio: ['ignore', 'pipe', 'pipe'] });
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
  await c.connect(PORT, token);
  await c.initialize();
  clients.push(c);
  allPeers.push(c);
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
    // 无 token：预期升级被拒（401/403）
    try {
      await connectWs({ port: PORT });
      note('无 token 连接未被拒绝——鉴权缺失，需人工判定');
      throw new Error('no-token connection was accepted');
    } catch (err) {
      if (err instanceof WsUpgradeError) note(`无 token → HTTP ${err.statusCode}（符合预期）`);
      else throw err;
    }
    // 错 token：预期拒绝
    try {
      await connectWs({ port: PORT, token: `wrong-${crypto.randomBytes(8).toString('hex')}` });
      throw new Error('wrong-token connection was accepted');
    } catch (err) {
      if (err instanceof WsUpgradeError) note(`错 token → HTTP ${err.statusCode}（符合预期）`);
      else throw err;
    }
    // 正确 token：升级 + initialize 成功；该连接保留为客户端 A（后续场景复用）
    clientA = new WsAppServerClient('spike-A');
    await clientA.connect(PORT, token);
    await clientA.initialize();
    clients.push(clientA);
    allPeers.push(clientA);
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
    const [, endA, endB] = await settleAll([
      clientA.startTurn(threadA, `Reply with exactly this token and nothing else: ${tagA}`).catch(() => {}),
      waitTurnEnd(clientA, threadA, 'A', s1Start).then((r) => r.hit),
      (async () => {
        await clientB.startTurn(threadB, `Reply with exactly this token and nothing else: ${tagB}`);
        return waitTurnEnd(clientB, threadB, 'B', s1Start).then((r) => r.hit);
      })(),
    ]);

    const textA = agentText(clientA, threadA);
    const textB = agentText(clientB, threadB);
    note(`A 收到回复含 ${tagA}: ${textA.includes(tagA)}；B 收到回复含 ${tagB}: ${textB.includes(tagB)}`);

    // 并行性：两 turn 生命周期区间必须重叠（同进程内真并发）
    const aStart = clientA.notifications.find((n) => n.method === 'turn/started' && n.params?.threadId === threadA)?.t ?? s1Start;
    const aEnd = endA.t;
    const bStart = clientB.notifications.find((n) => n.method === 'turn/started' && n.params?.threadId === threadB)?.t ?? s1Start;
    const bEnd = endB.t;
    const overlap = aStart < bEnd && bStart < aEnd;
    note(`turn 区间 A=[${aStart - s1Start},${aEnd - s1Start}]ms B=[${bStart - s1Start},${bEnd - s1Start}]ms 重叠=${overlap}`);
    if (!textA.includes(tagA)) throw new Error(`A 未收到自己的回复（text=${textA.slice(0, 120)}）`);
    if (!textB.includes(tagB)) throw new Error(`B 未收到自己的回复（text=${textB.slice(0, 120)}）`);
    if (!overlap) throw new Error('两 turn 时间区间无重叠，未观察到并行');
  });

  await scenario('S2', '事件路由：一方的 turn 事件是否泄漏给另一方', async ({ note }) => {
    const clientB = clients.find((c) => c.name === 'spike-B');
    if (!clientB || !threadA || !threadB) throw new Error('依赖 S1 数据（threadA/threadB/B 客户端）');
    // B 的通知里找 A 的 thread 事件（含 item/*、turn/*、thread/* 全类）
    const leakedToB = clientB.notifications.filter((n) => n.params?.threadId === threadA);
    const leakedToA = clientA.notifications.filter((n) => n.params?.threadId === threadB);
    note(`B 收到 threadA 事件数=${leakedToB.length}；A 收到 threadB 事件数=${leakedToA.length}`);
    if (leakedToB.length > 0) note(`泄漏样本 method=${leakedToB[0].method}`);
    if (leakedToB.length === 0 && leakedToA.length === 0) {
      note('双方各自只收到自己 thread 的事件——按连接隔离（与官方 ws 测试一致）');
    } else {
      note('存在跨连接事件泄漏——影响 runtime 事件流过滤策略，需人工判定');
    }
    // 全量通知分类快照（含非 thread 通知，判断是否有进程级广播）
    const methodCounts = {};
    for (const c of clients) for (const n of c.notifications) methodCounts[n.method] = (methodCounts[n.method] ?? 0) + 1;
    note(`通知 method 分布=${JSON.stringify(methodCounts)}`);
  });

  // ---------- S3 同 thread 双端 ----------
  await scenario('S3', '同 thread 双端：B 操作 A 的 thread（idle 后 + 运行中 + resume）', async ({ note }) => {
    const clientB = clients.find((c) => c.name === 'spike-B');
    if (!clientB || !threadA) throw new Error('依赖 S1 数据');

    // 3a. A 的 thread 空闲时，B 直接 turn/start（事件可能回到 B，也可能只回 A——两端都盯）
    const tag3a = randTag('S3a');
    const t3a = Date.now();
    try {
      await clientB.startTurn(threadA, `Reply with exactly this token and nothing else: ${tag3a}`);
      const { peer } = await waitTurnEndAny([clientA, clientB], threadA, t3a, 'S3a');
      note(`3a idle 后 B turn/start 被接受，turn 终态通知落在 ${peer.name}，回复含标记=${agentText(clientB, threadA).includes(tag3a) || agentText(clientA, threadA).includes(tag3a)}`);
    } catch (err) {
      note(`3a idle 后 B turn/start 被拒绝：${err.message.slice(0, 200)}`);
    }

    // 3b. A 的 turn 运行中，B 再 turn/start 同 thread（关键语义：注入 / 排队 / 拒绝）
    const tag3bA = randTag('S3bA');
    const tag3bB = randTag('S3bB');
    const t3b = Date.now();
    let aRunningTurnId = null;
    await settleAll([
      clientA.startTurn(threadA, `Count from 1 to 20, one number per line, then the token ${tag3bA}. Nothing else.`).catch(() => {}),
      clientA.waitFor((n) => n.t >= t3b && n.method === 'turn/started' && n.params?.threadId === threadA, TURN_TIMEOUT, 'S3b A turn/started').then((n) => {
        aRunningTurnId = n.params?.turn?.id ?? null;
        return clientB.startTurn(threadA, `Reply with exactly this token and nothing else: ${tag3bB}`)
          .then((res) => {
            const bTurnId = res?.turn?.id ?? null;
            const same = aRunningTurnId && bTurnId === aRunningTurnId;
            note(`3b 运行中 B turn/start 被接受：B 响应 turn.id 尾号=${bTurnId ? bTurnId.slice(-4) : '(无)'}，A 运行中 turn.id 尾号=${aRunningTurnId ? aRunningTurnId.slice(-4) : '(无)'}${same ? '——同一 turn，B 的输入注入运行中的 turn' : '——不同 turn（排队执行）'}`);
          })
          .catch((err) => note(`3b 运行中 B turn/start 被拒绝：${err.message.slice(0, 200)}`));
      }),
      waitTurnEndAny([clientA, clientB], threadA, t3b, 'S3b').then(() => {}),
    ]);
    const txtA3b = agentText(clientA, threadA);
    note(`3b A 聚合文本：含自身标记=${txtA3b.includes(tag3bA)}，含 B 注入标记=${txtA3b.includes(tag3bB)}；B 收到该 thread 的 item/* 数=${clientB.notifications.filter((n) => String(n.method ?? '').startsWith('item/') && n.params?.threadId === threadA).length}（turn/start 不附着，B 无事件）`);
    // 3b 之后 A/B 各自看到了什么（同 thread 的事件去了哪）
    note(`3b 后 A 收到 threadA 的 turn/completed 数=${clientA.notifications.filter((n) => n.method === 'turn/completed' && n.params?.threadId === threadA).length}`);
    note(`3b 后 B 收到 threadA 的事件数=${clientB.notifications.filter((n) => n.params?.threadId === threadA).length}`);

    // 3c. B 以 thread/resume 重入 A 的 thread；随后 A 再起 turn 验证附着双收
    try {
      const res = await clientB.resumeThread(threadA);
      note(`3c B thread/resume 成功：status=${JSON.stringify(res?.thread?.status)}`);
      const tag3c = randTag('S3c');
      const t3c = Date.now();
      await clientA.startTurn(threadA, `Reply with exactly this token and nothing else: ${tag3c}`);
      await waitTurnEnd(clientA, threadA, 'S3c', t3c);
      note(`3c resume 后 A 再起 turn：A 收到=${agentText(clientA, threadA).includes(tag3c)}，B 同时收到=${agentText(clientB, threadA).includes(tag3c)}（thread/resume 加入附着集合，事件双收）`);
    } catch (err) {
      note(`3c B thread/resume 失败：${err.message.slice(0, 200)}`);
    }
  });

  // ---------- S4 共享目录并发写（ws 常驻 + stdio 实例同时跑 turn） ----------
  await scenario('S4', '共享目录并发写：ws turn 与 stdio 实例 turn 同时进行', async ({ note }) => {
    const tagW = randTag('S4w');
    const tagS = randTag('S4s');
    const stdio = new StdioAppServerClient();
    await stdio.start(tmp);
    allPeers.push(stdio);
    try {
      const threadS = await stdio.startThread(tmp);
      note(`stdio 实例 thread=${shortId(threadS)}（独立 codex 进程）`);
      const midT = Date.now();
      const mid = snapshotCodexHome();
      await settleAll([
        (async () => {
          await clientA.startTurn(threadA, `Reply with exactly this token and nothing else: ${tagW}`);
          await waitTurnEnd(clientA, threadA, 'S4-ws', midT);
        })(),
        (async () => {
          await stdio.startTurn(threadS, `Reply with exactly this token and nothing else: ${tagS}`);
          await waitTurnEnd(stdio, threadS, 'S4-stdio', midT);
        })(),
      ]);
      note(`两个进程的 turn 均正常完成（ws 含 ${tagW}=${agentText(clientA, threadA).includes(tagW)}，stdio 含 ${tagS}=${agentText(stdio, threadS).includes(tagS)}）`);

      // 等落盘稳定后对比快照
      await new Promise((r) => setTimeout(r, 1500));
      const after = snapshotCodexHome();
      const midDiff = diffSnapshot(mid, after);
      note(`sessions 新增文件 ${midDiff.added.length} 个，变更 ${midDiff.changed.length} 个`);
      for (const f of midDiff.added.slice(0, 10)) note(`  + ${f}`);

      // 完整性：新增 rollout 文件逐行 JSON.parse
      const home = path.join(os.homedir(), '.codex');
      let parseOk = 0;
      const parseBad = [];
      for (const rel of midDiff.added) {
        const p = path.join(home, rel);
        try {
          const lines = fs.readFileSync(p, 'utf8').split('\n').filter((l) => l.trim());
          for (const l of lines) JSON.parse(l);
          parseOk += 1;
        } catch (err) {
          parseBad.push(`${rel}: ${err.message.slice(0, 80)}`);
        }
      }
      note(`新增 rollout JSONL 完整性：${parseOk} 个全部可解析，坏文件 ${parseBad.length} 个`);
      for (const b of parseBad) note(`  ! ${b}`);

      // thread → rollout 文件一一对应（文件内容含 threadId）
      const ids = [threadA, threadS];
      for (const id of ids) {
        const hit = midDiff.added.find((rel) => {
          try {
            return fs.readFileSync(path.join(home, rel), 'utf8').includes(id);
          } catch { return false; }
        });
        note(`thread ${shortId(id)} → ${hit ? `独立 rollout 文件（${path.basename(hit).slice(0, 40)}…）` : '未找到对应新文件（可能复用 S1 已建文件）'}`);
      }

      // 服务器/实例日志中锁冲突迹象
      const lockHints = [...residentLog, ...stdio.stderrLines].filter((l) => /lock|busy|EAGAIN|poison|corrupt/i.test(l)).slice(0, 5);
      note(`日志锁冲突迹象：${lockHints.length === 0 ? '无' : lockHints.join(' | ').slice(0, 300)}`);
    } finally {
      stdio.kill();
    }
  });

  // ---------- S5 客户端断线影响 ----------
  await scenario('S5', '客户端断线：A 中途崩溃，B 与常驻实例是否受影响', async ({ note }) => {
    const clientB = clients.find((c) => c.name === 'spike-B');
    if (!clientB || !threadA || !threadB) throw new Error('依赖 S1 数据');
    const clientC = await newClient('spike-C');
    const tag5a = randTag('S5a');
    const tag5b = randTag('S5b');
    const t5 = Date.now();

    // A 起一个较长 turn，turn/started 后立刻突然断开（不发 close 帧，模拟崩溃）
    const aTurnPromise = clientA.startTurn(threadA, `Count from 1 to 20, one number per line, then the token ${tag5a}. Nothing else.`);
    await clientA.waitFor((n) => n.t >= t5 && n.method === 'turn/started' && n.params?.threadId === threadA, TURN_TIMEOUT, 'S5 A turn/started');
    clientA.destroy();
    note('A 在 turn 运行中突然断开（TCP 直毁，不发 close 帧）');
    aTurnPromise.catch(() => { /* 断线后请求结果不可知，忽略 */ });

    // B 立即以 thread/resume 重入 A 的 thread——孤儿 turn 在服务端是否继续跑？
    try {
      const res = await clientB.resumeThread(threadA);
      note(`B thread/resume A 的 thread 成功：${JSON.stringify(res).slice(0, 160)}`);
      const { hit } = await waitTurnEnd(clientB, threadA, 'S5-resumed-threadA', t5, 90_000);
      note(`resume 后 B 收到 threadA 的 ${hit.method}——断线客户端的 turn 在服务端继续运行并转发给了重入方`);
    } catch (err) {
      note(`B thread/resume 后未观察到 turn 终态：${err.message.slice(0, 160)}（turn 可能随断线被中止）`);
    }

    // B 自己的 turn 不受影响
    await clientB.startTurn(threadB, `Reply with exactly this token and nothing else: ${tag5b}`);
    await waitTurnEnd(clientB, threadB, 'S5-B', t5);
    note(`断线后 B 自己的 turn 正常完成（含标记=${agentText(clientB, threadB).includes(tag5b)}）`);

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
  .finally(() => {
    for (const c of clients) { try { c.close(); } catch { /* 已关 */ } }
    killTree(resident);
    // 临时目录保留（含 report.json 供复盘），随系统清理；不落仓库
  });
