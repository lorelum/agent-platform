/**
 * 断连对账（#126）：app-server ws 断开期间，turn 终态通知随旧连接丢失
 * （app-server 不重放通知）；app-server 崩溃重启则 turn 随进程死亡。
 * 重连成功后对本进程在飞（turnActive）会话逐个对账，防止会话行与
 * idle 评估双搁浅（#122 验收发现 1：stale turns=1 → idle 永不触发）。
 *
 * 判据（live 实测 2026-09-15，VPS，gpt-5.6-luna 经网关链路）：
 * thread/list 的 status 为内存态对象 {type}——
 *   - 在飞 turn → type:"active"（另见 activeFlags 数组）
 *   - turn 终结后 → 非 active 值；实测正常完成亦标 "systemError"，
 *     故终结不区分 completed/failed，统一按 session.error 收敛（failed）：
 *     结果未确认，rollout 完整可经 threadId resume 复核。
 * 未识别 type / thread 不在列表页 → unknown 保守不动（fail-closed：
 * 误杀活 turn 的代价大于暂缓收敛一轮）。
 */

/** thread 活性三值：active=turn 在飞；terminal=已终结；unknown=无法判定。 */
export type ThreadLiveness = 'active' | 'terminal' | 'unknown';

/**
 * 已知终结态 type 集合。两个世界（live 实测 2026-09-16）：
 * - 内存态（app-server 未重启，瞬断场景）："systemError"（正常完成亦标此值）
 * - rollout 恢复态（app-server 重启后 thread/list 从磁盘读）："notLoaded"
 *   —— thread 不在当前进程内存，其 turn 不可能仍在跑（瞬断中的活 thread
 *   恒为内存态 "active"，恰好二分）。其余值为防御性兼容。
 */
const TERMINAL_THREAD_STATUS_TYPES = new Set(['systemError', 'notLoaded', 'idle', 'completed', 'error', 'stopped']);

/** thread/list 首页条数：在飞 thread 的 updatedAt 持续刷新，必在首页。 */
const THREAD_LIST_LIMIT = 50;

/** status → 活性三值（窄化判别，不识别的形态一律 unknown）。 */
export function livenessFromThreadStatus(status: unknown): ThreadLiveness {
  if (typeof status !== 'object' || status === null || !('type' in status)) return 'unknown';
  const type = status.type;
  if (type === 'active') return 'active';
  if (typeof type === 'string' && TERMINAL_THREAD_STATUS_TYPES.has(type)) return 'terminal';
  return 'unknown';
}

/** 对账所需的 app-server 调用面（AppServerBackend 子集，测试可注入 fake）。 */
export type ReconcileBackend = {
  call(method: string, params: unknown): Promise<unknown>;
};

/** 对账所需的会话面（CodexSession 子集）。 */
export type ReconcileSession = {
  getThreadId(): string | null;
  hasActiveTurn(): boolean;
};

/** 收敛动作（index.ts 装配：删注册表 + 发 session.error 事件）。 */
export type SettleSession = (sessionId: string, reason: string) => void;

/** thread/list 响应 → threadId → status 映射（形态不符返回空 map=全 unknown）。 */
function threadStatusMap(raw: unknown): Map<string, unknown> {
  const map = new Map<string, unknown>();
  if (typeof raw !== 'object' || raw === null || !('data' in raw)) return map;
  const data = raw.data;
  if (!Array.isArray(data)) return map;
  for (const item of data) {
    if (typeof item !== 'object' || item === null || !('id' in item)) continue;
    const id = item.id;
    if (typeof id !== 'string' || id === '') continue;
    map.set(id, 'status' in item ? item.status : undefined);
  }
  return map;
}

/**
 * 对账一轮：遍历在飞会话，按 thread 活性收敛。
 * 返回收敛数。线程内不 await settle（同步回调，动作归装配层）。
 * 若某保留（active）会话的 turn/completed 此后迟到到达，既有通知路径
 * 仍会发 session.ended——DB 以真实事件为准覆盖，良性。
 */
export async function reconcileActiveTurns(
  backend: ReconcileBackend,
  sessions: Map<string, ReconcileSession>,
  settle: SettleSession,
  log: (msg: string) => void,
): Promise<number> {
  const pending: Array<[string, ReconcileSession]> = [];
  for (const entry of sessions.entries()) {
    if (entry[1].hasActiveTurn()) pending.push(entry);
  }
  if (pending.length === 0) return 0;

  let statuses: Map<string, unknown>;
  try {
    statuses = threadStatusMap(await backend.call('thread/list', { limit: THREAD_LIST_LIMIT }));
  } catch (err) {
    // 对账源失败 = 本轮无法证明任何事，整体不动（fail-closed，下轮重连再试）
    log(`thread/list 失败，本轮不对账：${err instanceof Error ? err.message : String(err)}`);
    return 0;
  }

  let settled = 0;
  for (const [sessionId, session] of pending) {
    const threadId = session.getThreadId();
    if (threadId === null) continue; // 防御：turnActive 蕴含 threadId（start 赋值顺序保证）
    const liveness = livenessFromThreadStatus(statuses.get(threadId));
    if (liveness === 'active') continue; // 活 turn：保留，后续事件自然到达
    if (liveness === 'unknown') {
      log(`thread ${threadId} status 无法判定（不在首页或未识别值），暂缓收敛`);
      continue;
    }
    settle(sessionId, `turn 终结于 app-server 断连窗口（thread ${threadId} 终态），结果未确认，可经 threadId resume`);
    settled++;
  }
  return settled;
}
