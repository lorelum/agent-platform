import { createContext, useCallback, useContext, useMemo, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { ApiError } from '../api/client';
import { Icon } from './Icon';
import type { IconName } from './Icon';

export function ErrorBanner({ error }: { error: unknown }) {
  if (error == null) return null;
  const message = error instanceof Error ? error.message : String(error);
  const verbose = message.length > 90 || message.includes('\n');
  const firstLine = verbose ? message.trim().split('\n', 1)[0] : message;
  const diagnostics = error instanceof ApiError ? [error.code, error.traceId].filter(Boolean).join(' · ') : '';
  return (
    <div className="banner banner-error" role="alert">
      <Icon name="alert" size={16} />
      <div className="banner-body">
        <div>{firstLine.length > 90 ? `${firstLine.slice(0, 90)}…` : firstLine || '操作失败'}</div>
        {verbose || diagnostics ? (
          <details className="error-details">
            <summary>错误详情</summary>
            {verbose ? <div>{message}</div> : null}
            {diagnostics ? <span className="mono">{diagnostics}</span> : null}
          </details>
        ) : null}
      </div>
    </div>
  );
}

export function FeedbackBanner({
  tone = 'info',
  title,
  children,
}: {
  tone?: 'info' | 'success' | 'warning' | 'danger';
  title?: string;
  children?: ReactNode;
}) {
  const cls = tone === 'danger' ? 'banner-error' : `banner-${tone}`;
  const icon: IconName =
    tone === 'success' ? 'check-circle' : tone === 'warning' || tone === 'danger' ? 'alert' : 'info';
  return (
    <div className={`banner ${cls}`} role={tone === 'danger' ? 'alert' : 'status'}>
      <Icon name={icon} size={16} />
      <div className="banner-body">
        {title ? <strong>{title}</strong> : null}
        {children}
      </div>
    </div>
  );
}

export function InfoBanner({
  title,
  tone = 'info',
  children,
}: {
  title: string;
  tone?: 'info' | 'success' | 'warning';
  children?: ReactNode;
}) {
  return (
    <FeedbackBanner tone={tone} title={title}>
      {children}
    </FeedbackBanner>
  );
}

export type ToastTone = 'success' | 'info' | 'warning' | 'error';

type ToastItem = {
  id: number;
  tone: ToastTone;
  message: string;
};

type ToastApi = {
  show: (message: string, tone?: ToastTone, durationMs?: number) => void;
  success: (message: string) => void;
  info: (message: string) => void;
  warning: (message: string) => void;
  error: (message: string) => void;
};

const noop = () => {};
const fallbackToast: ToastApi = { show: noop, success: noop, info: noop, warning: noop, error: noop };
const ToastContext = createContext<ToastApi>(fallbackToast);

export function useToast() {
  return useContext(ToastContext);
}

export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<ToastItem[]>([]);
  const nextId = useRef(1);

  const dismiss = useCallback((id: number) => {
    setItems((current) => current.filter((item) => item.id !== id));
  }, []);

  const show = useCallback(
    (message: string, tone: ToastTone = 'info', durationMs = 3600) => {
      const id = nextId.current++;
      setItems((current) => [...current.slice(-3), { id, tone, message }]);
      if (durationMs > 0) {
        window.setTimeout(() => dismiss(id), durationMs);
      }
    },
    [dismiss],
  );

  const api = useMemo<ToastApi>(
    () => ({
      show,
      success: (message) => show(message, 'success', 3200),
      info: (message) => show(message, 'info', 3600),
      warning: (message) => show(message, 'warning', 4500),
      error: (message) => show(message, 'error', 5500),
    }),
    [show],
  );

  return (
    <ToastContext.Provider value={api}>
      {children}
      {items.length > 0 ? (
        <div className="toast-region" aria-live="polite" aria-label="系统通知">
          {items.map((item) => {
            const icon: IconName =
              item.tone === 'success'
                ? 'check-circle'
                : item.tone === 'warning' || item.tone === 'error'
                  ? 'alert'
                  : 'info';
            return (
              <div key={item.id} className={`toast toast-${item.tone}`} role="status">
                <Icon name={icon} size={16} className="toast-icon" />
                <span style={{ flex: 1, minWidth: 0 }}>{item.message}</span>
                <button
                  type="button"
                  className="btn btn-ghost btn-icon-only btn-small"
                  aria-label="关闭通知"
                  onClick={() => dismiss(item.id)}
                  style={{ width: 22, height: 22 }}
                >
                  <Icon name="x" size={12} />
                </button>
              </div>
            );
          })}
        </div>
      ) : null}
    </ToastContext.Provider>
  );
}
