import { Icon } from './Icon';

const STATUS_LABELS: Record<string, string> = {
  running: '运行中',
  creating: '启动中',
  released: '已休眠',
  deleting: '删除中',
  failed: '异常',
  healthy: '已就绪',
  ok: '正常',
  'upstream-error': '上游异常',
  synced: '已同步',
  pending: '处理中',
  accepted: '处理中',
  dispatched: '执行中',
  completed: '已完成',
  superseded: '已被覆盖',
  connecting: '连接中',
  reconnecting: '重连中',
  unavailable: '不可用',
  unregistered: '未连接',
  cached: '已缓存',
  probing: '探测中',
  image_pull_backoff: '镜像拉取失败',
  quota_exceeded: '资源配额不足',
  pvc_conflict: '存储卷冲突',
  ready_timeout: '启动超时',
  object_missing: '底层资源丢失',
  spec_drift: '配置不一致',
  runtime_unavailable: '运行通道断开',
  provision_failed: '创建失败',
  auth_rejected: '认证失败',
  version_mismatch: '版本不匹配',
  deadline: '请求超时',
  dial_refused: '连接被拒绝',
  none: '未应用',
  activating: '应用中',
  applying: '应用中',
  activated: '已生效',
  partial: '部分完成',
  unknown: '状态待确认',
  succeeded: '已完成',
  skipped: '已跳过',
};

export function statusLabel(value: string) {
  return STATUS_LABELS[value] ?? value;
}

export function StatusBadge({ value }: { value: string }) {
  const tone = ['running', 'healthy', 'ok', 'synced', 'activated', 'succeeded', 'completed'].includes(value)
    ? 'ok'
    : ['failed', 'upstream-error'].includes(value)
      ? 'error'
      : ['partial', 'unknown', 'unavailable', 'reconnecting'].includes(value)
        ? 'warn'
        : [
              'creating',
              'connecting',
              'applying',
              'activating',
              'pending',
              'accepted',
              'dispatched',
              'probing',
              '探测中',
            ].includes(value)
          ? 'info'
          : 'neutral';
  const spinning = tone === 'info';
  return (
    <span className={`badge badge-${tone}`}>
      {spinning ? (
        <Icon name="spinner" size={12} className="spin" />
      ) : (
        <span className="badge-dot" aria-hidden="true" />
      )}
      {statusLabel(value)}
    </span>
  );
}
