/**
 * session.error 载荷构造（#187 期1：错误码穿透）
 *
 * code 封闭枚举真源 = ipc.schema.json eventParams.error.code：
 * - upstream_timeout / upstream_unavailable：网关数据面错误码透传
 *   （internal/gateway/proxy.go errorHandler，HTTP 504/502 的 JSON 信封
 *   {"code":...}——codex app-server 把响应文本嵌进 turn/failed 的
 *   error.message，此处按子串识别）
 * - retriable：确定未受理的可重试瞬时失败——**期 1 无发射点**（本层拿不到
 *   「RPC 显式拒绝 vs 传输失败」的可分证据面），期 2/3 启用
 * - unknown：结果未知（可能已计费/已触发工具副作用）
 * - terminal：确定失败
 * 消费侧（Go）对枚举外/缺失 code fail-closed：按 terminal 处理并保留原码。
 */

/** session.error 错误码（封闭枚举，与 ipc.schema.json 同步维护）。 */
export type SessionErrorCode =
  | 'upstream_timeout'
  | 'upstream_unavailable'
  | 'retriable'
  | 'unknown'
  | 'terminal';

/** session.error 的 error 载荷（发射唯一形态：code+message 双必填）。 */
export type SessionErrorPayload = { code: SessionErrorCode; message: string };

/** 发射来源（分类依据是来源维度，不是猜测 message 语义）。 */
export type SessionErrorSource = 'turn' | 'start' | 'reconcile';

/** 网关数据面错误码（子串命中即透传；网关侧定义不在本期改动面）。 */
const GATEWAY_CODES: readonly SessionErrorCode[] = ['upstream_timeout', 'upstream_unavailable'];

/**
 * 按发射来源构造 session.error 载荷：
 * - turn：app-server turn/failed 通知——turn 确定失败 → terminal；message
 *   携带网关错误码时透传（upstream_*）
 * - start：thread/turn 启动异常——RPC 显式拒绝与传输失败在本层不可分
 *   （请求可能已被受理，结果未知）→ unknown；网关码同样透传
 * - reconcile：断连对账收敛（#126）——turn 终态在断连通知黑洞里，结果未知
 *   （#182 拍板：勿归 terminal）。**不做网关码嗅探**：reason 是本进程自产
 *   文本，历史残留的网关码字样不构成当前失败的证据
 */
export function sessionErrorPayload(source: SessionErrorSource, message: string): SessionErrorPayload {
  if (source === 'reconcile') {
    return { code: 'unknown', message };
  }
  const gatewayCode = GATEWAY_CODES.find((c) => message.includes(c));
  if (gatewayCode !== undefined) {
    return { code: gatewayCode, message };
  }
  return { code: source === 'turn' ? 'terminal' : 'unknown', message };
}
