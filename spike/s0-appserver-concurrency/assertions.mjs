/**
 * S0 spike 断言纯函数（issue #63）——场景关键预期的集中定义。
 *
 * run.mjs 的用法是「取数 → 调用本文件函数 → 结果不满足即 throw」，
 * 因此 PASS 是断言级（行为符合预期），不是「脚本执行完成」。
 * 本文件不碰 IO / 网络；正反向用例见 assertions.test.mjs
 * （node --test，零模型额度即可验证「断言在错误数据上会失败」）。
 *
 * BROADCAST_METHODS 是 0.153.4 实测归类出的全连接广播集合（README 事件路由
 * 模型）。codex 升级后出现未知的广播方法会被判为泄漏而 FAIL——这是有意的
 * fail-closed：人工归类确认后把方法名补进白名单（对应 ADR 0002 重评估触发
 * 条件「事件路由与 #63 结论不符」）。
 */

/** 广播到所有连接的通知（与 per-thread 附着事件相对）。 */
export const BROADCAST_METHODS = new Set([
  'thread/started',
  'thread/status/changed',
  'thread/goal/cleared',
  'account/rateLimits/updated',
  'remoteControl/status/changed',
  'mcpServer/startupStatus/updated',
  'warning',
  'deprecationNotice',
]);

/**
 * 分类「本连接收到的、属于他人 thread 的事件」：合法广播 vs 非预期泄漏。
 * 提及判定：params.threadId 相等，或序列化后包含该 thread id（thread/started
 * 这类以对象嵌 id 的形状也能命中；uuid 子串误命中概率可忽略）。
 * @param {{t:number,method:string,params:any}[]} notifications
 * @returns {{broadcast:{t:number,method:string,params:any}[], leaked:{t:number,method:string,params:any}[]}}
 */
export function classifyForeignEvents(notifications, foreignThreadId) {
  const broadcast = [];
  const leaked = [];
  for (const n of notifications) {
    const params = n.params ?? {};
    const mentions =
      params.threadId === foreignThreadId ||
      JSON.stringify(params).includes(foreignThreadId);
    if (!mentions) continue;
    (BROADCAST_METHODS.has(n.method) ? broadcast : leaked).push(n);
  }
  return { broadcast, leaked };
}

/** 两个 turn 生命周期区间 [start, end) 是否重叠（S1 并行性判定）。 */
export function intervalsOverlap(a, b) {
  return a.start < b.end && b.start < a.end;
}

/**
 * S3 运行中注入语义核验：发起方（附着连接）的聚合文本应同时含
 * 自身标记与被注入方标记。
 * @returns {{ownIncluded:boolean, injectedIncluded:boolean}}
 */
export function evaluateInjection(aggregateText, ownTag, injectedTag) {
  return {
    ownIncluded: aggregateText.includes(ownTag),
    injectedIncluded: aggregateText.includes(injectedTag),
  };
}

/** JSONL 完整性：全部行可解析返回 null，否则返回首个坏行描述（含原因）。 */
export function firstBadJsonlLine(text) {
  for (const line of text.split('\n')) {
    if (!line.trim()) continue;
    try {
      JSON.parse(line);
    } catch (err) {
      return `${line.slice(0, 60)}… => ${err.message}`;
    }
  }
  return null;
}

/**
 * S4 rollout 完整性与隔离性核验（三轮 review 后定稿：结构性正确，不依赖读取时机推理）。
 *
 * - 候选集只用于**定位** thread 的 rollout 文件（按内容含 threadId），并按 *.jsonl
 *   过滤——共享状态库（state_N.sqlite / -wal）合法包含多 thread 引用，不参与
 *   rollout 隔离断言（真实跑曾因此误报 FAIL，回归用例见 assertions.test.mjs）；
 * - 定位后对目标文件**再读一次此刻的最终内容**做 JSONL 全文解析——即使定位阶段
 *   拿到的是旧快照，并发追加的坏行也在这里被抓住（assertions.test.mjs 有专门的
 *   对抗用例：定位读旧快照、磁盘已损坏，断言必须 FAIL）；
 * - S4 窗口完整性扫描覆盖窗口内 added + changed 的全部 *.jsonl，不只目标文件。
 *
 * readText 由调用方注入（run.mjs 用 fs 实读；测试用 fixture），harness 与测试
 * 走同一条代码路径——测试证明的是 harness 实际用的逻辑，不是平行实现。
 *
 * @param {{
 *   readText: (rel: string) => string,
 *   candidateRels: string[],
 *   s4WindowRels: string[],
 *   threadIds: string[],
 * }} args
 * @returns {{byThread: Map<string,string>, s4JsonlParsed: number, s4JsonlTotal: number}}
 */
export function verifyRollouts({ readText, candidateRels, s4WindowRels, threadIds }) {
  const short = (s) => (s.length > 24 ? `${s.slice(0, 12)}…${s.slice(-6)}` : s);

  // 1) S4 窗口（added + changed）全部 *.jsonl 逐行可解析（非 jsonl 文件不在此列）
  let s4JsonlParsed = 0;
  let s4JsonlTotal = 0;
  const s4Bad = [];
  for (const rel of s4WindowRels) {
    if (!rel.endsWith('.jsonl')) continue;
    s4JsonlTotal += 1;
    const bad = firstBadJsonlLine(readText(rel));
    if (bad) s4Bad.push(`${rel}: ${bad}`);
    else s4JsonlParsed += 1;
  }
  if (s4Bad.length > 0) {
    throw new Error(`S4 并发窗口 rollout 存在坏行（${s4Bad.length}/${s4JsonlTotal} 个坏文件）：${s4Bad[0]}`);
  }

  // 2) 定位 + 隔离（仅 *.jsonl 的 rollout 文件）：任一候选 rollout 不得包含
  //    多个 thread 的内容（蕴含两 thread 不同文件）。共享状态库（sqlite/-wal）
  //    合法含多 thread 引用，不在此列。
  const byThread = new Map(threadIds.map((id) => [id, null]));
  for (const rel of candidateRels) {
    if (!rel.endsWith('.jsonl')) continue;
    const text = readText(rel);
    const hits = threadIds.filter((id) => text.includes(id));
    if (hits.length === 0) continue;
    if (hits.length > 1) {
      throw new Error(`多个 thread（${hits.map(short).join(' & ')}）的内容写进同一 rollout 文件（未按 thread 隔离）：${rel}`);
    }
    if (!byThread.get(hits[0])) byThread.set(hits[0], rel);
  }
  for (const id of threadIds) {
    if (!byThread.get(id)) throw new Error(`thread ${short(id)} 未在候选文件中找到对应 rollout 文件`);
  }

  // 3) 目标文件最终内容重读 + 全文解析（含并发追加部分；不信任定位阶段的文本快照）
  for (const [id, rel] of byThread) {
    const bad = firstBadJsonlLine(readText(rel));
    if (bad) throw new Error(`thread ${short(id)} 的 rollout 最终全文存在坏行（含并发追加部分） ${rel}：${bad}`);
  }

  return { byThread, s4JsonlParsed, s4JsonlTotal };
}
