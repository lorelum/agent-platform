// 共享小组件（手写样式，无 UI 组件库——#137 最小依赖）。
import type { ReactNode } from 'react';
import { ApiError } from './api/client';

/** 结构化错误横幅：ApiError 展示 status/code/message/traceId；其它错误展示文案。非静默。 */
export function ErrorBanner({ error }: { error: unknown }) {
  if (error === null || error === undefined) return null;
  if (error instanceof ApiError) {
    return (
      <div className="banner banner-error" role="alert">
        <div className="banner-title">
          请求失败 · {error.status}
          {error.code ? ` · ${error.code}` : ''}
        </div>
        <div>{error.message}</div>
        {error.traceId ? <div className="banner-meta">traceId: {error.traceId}</div> : null}
      </div>
    );
  }
  return (
    <div className="banner banner-error" role="alert">
      <div className="banner-title">未知错误</div>
      <div>{error instanceof Error ? error.message : String(error)}</div>
    </div>
  );
}

/** 受理/成功类提示横幅（202 受理制展示："已受理"而非"已生效"）。 */
export function InfoBanner({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="banner banner-info" role="status">
      <div className="banner-title">{title}</div>
      {children}
    </div>
  );
}

/** 状态徽章（容器状态 / 通道状态 / 网关健康等）。 */
export function StatusBadge({ value }: { value: string }) {
  const tone = STATUS_TONES[value] ?? 'neutral';
  return <span className={`badge badge-${tone}`}>{value}</span>;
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

export function Loading({ label = '加载中…' }: { label?: string }) {
  return <div className="loading">{label}</div>;
}

/** 手写模态对话框（二段确认 / 表单编辑）。 */
export function Dialog({
  title,
  onDismiss,
  children,
}: {
  title: string;
  onDismiss: () => void;
  children: ReactNode;
}) {
  return (
    <div
      className="dialog-overlay"
      role="presentation"
      onClick={(e) => {
        if (e.target === e.currentTarget) onDismiss();
      }}
    >
      <div className="dialog" role="dialog" aria-modal="true" aria-label={title}>
        <div className="dialog-header">
          <h3>{title}</h3>
          <button type="button" className="btn btn-ghost" onClick={onDismiss}>
            关闭
          </button>
        </div>
        <div className="dialog-body">{children}</div>
      </div>
    </div>
  );
}

/** 键值只读展示（详情字段）。value 为 null/undefined 时显示 —。 */
export function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="field">
      <div className="field-label">{label}</div>
      <div className="field-value">{children}</div>
    </div>
  );
}
