// 共享小组件（手写样式，无 UI 组件库——#137 最小依赖）。
import { useEffect, useId, type ReactNode } from 'react';
import { ApiError } from './api/client';

/** 结构化错误横幅：ApiError 展示可诊断信息；其它错误也不静默。 */
export function ErrorBanner({ error }: { error: unknown }) {
  if (error === null || error === undefined) return null;
  if (error instanceof ApiError) {
    const title = error.status === 0 ? '网络请求失败' : `请求失败 · ${error.status}`;
    return (
      <div className="banner banner-error" role="alert">
        <div className="banner-title">
          {title}
          {error.code ? ` · ${error.code}` : ''}
        </div>
        <div>{error.message}</div>
        {error.traceId ? <div className="banner-meta">traceId: {error.traceId}</div> : null}
      </div>
    );
  }
  return (
    <div className="banner banner-error" role="alert">
      <div className="banner-title">操作失败</div>
      <div>{error instanceof Error ? error.message : String(error)}</div>
    </div>
  );
}

/** 受理/成功类提示横幅（202 受理制展示“已受理”，不冒充已完成）。 */
export function InfoBanner({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="banner banner-info" role="status">
      <div className="banner-title">{title}</div>
      {children}
    </div>
  );
}

/** 状态徽章：接口值保持原样，用户看到更容易理解的中文。 */
export function StatusBadge({ value }: { value: string }) {
  const tone = STATUS_TONES[value] ?? 'neutral';
  return <span className={`badge badge-${tone}`}>{statusLabel(value)}</span>;
}

const STATUS_TONES: Record<string, string> = {
  running: 'ok',
  healthy: 'ok',
  ok: 'ok',
  synced: 'ok',
  creating: 'info',
  connecting: 'info',
  accepted: 'info',
  pending: 'info',
  reconnecting: 'warn',
  released: 'neutral',
  deleting: 'neutral',
  unregistered: 'neutral',
  cached: 'neutral',
  unavailable: 'warn',
  failed: 'error',
  'upstream-error': 'error',
};

const STATUS_LABELS: Record<string, string> = {
  running: '运行中',
  creating: '创建中',
  released: '已释放',
  deleting: '删除中',
  failed: '失败',
  healthy: '健康',
  ok: '正常',
  'upstream-error': '上游异常',
  synced: '已同步',
  pending: '处理中',
  accepted: '已受理',
  connecting: '连接中',
  reconnecting: '重连中',
  unavailable: '不可用',
  unregistered: '未注册',
  cached: '缓存',
  image_pull_backoff: '镜像拉取失败',
  quota_exceeded: '资源配额不足',
  pvc_conflict: '存储卷冲突',
  ready_timeout: '等待就绪超时',
  object_missing: '对象不存在',
  spec_drift: '对象规格漂移',
  runtime_unavailable: '运行时不可用',
  provision_failed: '供给失败',
  auth_rejected: '认证被拒绝',
  version_mismatch: '版本不匹配',
  deadline: '请求超时',
  dial_refused: '连接被拒绝',
};

export function statusLabel(value: string): string {
  return STATUS_LABELS[value] ?? value;
}

export function Loading({ label = '加载中…' }: { label?: string }) {
  return <div className="loading" role="status" aria-live="polite">{label}</div>;
}

/** 手写模态对话框（二段确认 / 表单编辑）。支持 Escape，忙碌时禁止误关。 */
export function Dialog({
  title,
  onDismiss,
  children,
  dismissDisabled = false,
}: {
  title: string;
  onDismiss: () => void;
  children: ReactNode;
  dismissDisabled?: boolean;
}) {
  const titleId = useId();

  useEffect(() => {
    if (dismissDisabled) return undefined;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') onDismiss();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [dismissDisabled, onDismiss]);

  return (
    <div
      className="dialog-overlay"
      role="presentation"
      onClick={(e) => {
        if (!dismissDisabled && e.target === e.currentTarget) onDismiss();
      }}
    >
      <div className="dialog" role="dialog" aria-modal="true" aria-labelledby={titleId} aria-busy={dismissDisabled}>
        <div className="dialog-header">
          <h3 id={titleId}>{title}</h3>
          <button type="button" className="btn btn-ghost" onClick={onDismiss} disabled={dismissDisabled}>
            关闭
          </button>
        </div>
        <div className="dialog-body">{children}</div>
      </div>
    </div>
  );
}

/** 键值只读展示（详情字段）。 */
export function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="field">
      <div className="field-label">{label}</div>
      <div className="field-value">{children}</div>
    </div>
  );
}

export function EmptyState({ children }: { children: ReactNode }) {
  return <div className="empty-state">{children}</div>;
}
