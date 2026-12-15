import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { ApiError } from '@/api/client';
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
  const timers = useRef<Map<number, number>>(new Map());

  const dismiss = useCallback((id: number) => {
    const timer = timers.current.get(id);
    if (timer !== undefined) {
      window.clearTimeout(timer);
      timers.current.delete(id);
    }
    setItems((current) => current.filter((item) => item.id !== id));
  }, []);

  useEffect(() => {
    const activeTimers = timers.current;
    return () => {
      for (const timer of activeTimers.values()) {
        window.clearTimeout(timer);
      }
      activeTimers.clear();
    };
  }, []);

  const show = useCallback(
    (message: string, tone: ToastTone = 'info', durationMs = 3600) => {
      const id = nextId.current++;
      setItems((current) => {
        const dropped = current.length >= 4 ? current.slice(0, current.length - 3) : [];
        for (const item of dropped) {
          const timer = timers.current.get(item.id);
          if (timer !== undefined) {
            window.clearTimeout(timer);
            timers.current.delete(item.id);
          }
        }
        return [...current.slice(-3), { id, tone, message }];
      });
      if (durationMs > 0) {
        const timer = window.setTimeout(() => {
          timers.current.delete(id);
          setItems((current) => current.filter((item) => item.id !== id));
        }, durationMs);
        timers.current.set(id, timer);
      }
    },
    [],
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
                <Icon name={icon} size={15} className="toast-icon" />
                <span className="flex-1">{item.message}</span>
                <button
                  type="button"
                  className="btn btn-ghost btn-icon-only btn-xs"
                  aria-label="关闭通知"
                  onClick={() => dismiss(item.id)}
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
