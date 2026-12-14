import type { Schemas } from '../../api/client';

export const activeRun: Record<Schemas['AgentRun']['status'], boolean> = {
  accepted: true, dispatching: true, running: true, succeeded: false, failed: false, unknown: false, cancelled: false,
};
export const runStatus: Record<Schemas['AgentRun']['status'], string> = {
  accepted: '已受理', dispatching: '派发中', running: '运行中', succeeded: '已完成',
  failed: '失败', unknown: '结果未知', cancelled: '已取消',
};
export function triggerLabel(source: Schemas['AgentRun']['source'], kind?: Schemas['AgentRunSummary']['triggerKind']) {
  switch (source) {
    case 'manual':
    case 'continuation': return '会话';
    case 'api': return 'API';
    case 'trigger': return kind === 'schedule' ? '定时' : kind === 'event' ? '事件' : '自动触发';
    default: return kind === 'schedule' ? '定时' : kind === 'event' ? '事件' : '自动触发';
  }
}
const reasons: Record<string, string> = {
  rule_disabled: '规则已停用', missed_while_offline: '控制面离线，未补发', worker_released: 'Worker 已释放',
  worker_unavailable: 'Worker 不可用', account_disabled: '账号已禁用', definition_unavailable: '定义不可用',
  dispatch_unavailable: '运行派发不可用', compaction_requires_history: '压缩上下文需要已有对话历史',
  custom_runtime_disabled: '此 Worker 未启用 Custom', profile_not_assigned: '此配置已从 Worker 移除',
  report_policy_unavailable: '当前配置不支持无人值守交付原件',
};
export function triggerReason(code: string | undefined) { return code ? (reasons[code] ?? code) : '未提供原因'; }
