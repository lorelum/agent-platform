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
 * rollout 隔离性核验（S4）：每个 thread 的内容只应出现在自己的 rollout 文件里。
 * 在「相对路径 → 文本」全集上检查所有 thread：
 * - shared 非空 = 有文件同时包含多个 thread 的内容（未隔离，蕴含"两 thread 同文件"）
 * - byThread 值为 null = 该 thread 找不到对应文件
 * @param {Map<string,string>} textByRelPath
 * @param {string[]} threadIds
 * @returns {{byThread:Map<string,string|null>, shared:{rel:string, threadIds:string[]}[]}}
 */
export function mapThreadsToRollouts(textByRelPath, threadIds) {
  const byThread = new Map(threadIds.map((id) => [id, null]));
  const shared = [];
  for (const [rel, text] of textByRelPath) {
    const hits = threadIds.filter((id) => text.includes(id));
    if (hits.length === 0) continue;
    if (hits.length > 1) shared.push({ rel, threadIds: hits });
    for (const id of hits) if (!byThread.get(id)) byThread.set(id, rel);
  }
  return { byThread, shared };
}
