import type { ReactNode } from 'react';
import { useCallback, useEffect, useRef, useState } from 'react';
import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { Icon } from './Icon';
import { ErrorBanner } from './Feedback';

export function Dialog({
  title,
  onDismiss,
  children,
  dismissDisabled = false,
  wide = false,
  size,
  className = '',
}: {
  title: string;
  onDismiss: () => void;
  children: ReactNode;
  dismissDisabled?: boolean;
  wide?: boolean;
  size?: 'compact' | 'default' | 'wide';
  className?: string;
}) {
  const resolvedSize = size ?? (wide ? 'wide' : 'default');
  const sizeClass =
    resolvedSize === 'wide' ? ' dialog-wide' : resolvedSize === 'compact' ? ' dialog-compact' : '';
  return (
    <BaseDialog.Root
      open
      onOpenChange={(open) => {
        if (!open && !dismissDisabled) onDismiss();
      }}
    >
      <BaseDialog.Portal>
        <BaseDialog.Backdrop className="dialog-overlay" forceRender />
        <BaseDialog.Popup
          className={`dialog${sizeClass} ${className}`.trim()}
          aria-describedby={undefined}
          aria-busy={dismissDisabled}
        >
          <div className="dialog-header">
            <BaseDialog.Title>{title}</BaseDialog.Title>
            <button
              type="button"
              className="btn btn-ghost btn-icon-only btn-small"
              onClick={onDismiss}
              disabled={dismissDisabled}
              aria-label="关闭"
            >
              <Icon name="x" size={15} />
            </button>
          </div>
          <div className="dialog-body">{children}</div>
        </BaseDialog.Popup>
      </BaseDialog.Portal>
    </BaseDialog.Root>
  );
}

export function ConfirmDialog({
  title,
  description,
  tone = 'danger',
  confirmLabel = '确认',
  cancelLabel = '取消',
  busy = false,
  disabled = false,
  error,
  onCancel,
  onConfirm,
  children,
}: {
  title: string;
  description?: ReactNode;
  tone?: 'primary' | 'danger';
  confirmLabel?: string;
  cancelLabel?: string;
  busy?: boolean;
  disabled?: boolean;
  error?: unknown;
  onCancel: () => void;
  onConfirm: () => void;
  children?: ReactNode;
}) {
  return (
    <Dialog title={title} onDismiss={onCancel} dismissDisabled={busy} className="dialog-confirmation">
      {description ? (
        <p style={{ fontSize: 'var(--text-base)', color: 'var(--ink-secondary)' }}>{description}</p>
      ) : null}
      {children}
      <ErrorBanner error={error} />
      <div className="dialog-actions">
        <button type="button" className="btn" onClick={onCancel} disabled={busy}>
          {cancelLabel}
        </button>
        <button
          type="button"
          className={`btn ${tone === 'danger' ? 'btn-danger' : 'btn-primary'}`}
          onClick={onConfirm}
          disabled={busy || disabled}
        >
          {busy ? '处理中…' : confirmLabel}
        </button>
      </div>
    </Dialog>
  );
}

export function useUnsavedChanges(_dirty: boolean) {
  return null;
}

export function useConfirmation() {
  const [request, setRequest] = useState<{ message: string; label: string } | null>(null);
  const resolveRef = useRef<((accepted: boolean) => void) | null>(null);
  useEffect(() => () => resolveRef.current?.(false), []);
  const confirm = useCallback((message: string, label = '放弃更改') => {
    const { promise, resolve } = Promise.withResolvers<boolean>();
    resolveRef.current?.(false);
    resolveRef.current = resolve;
    setRequest({ message, label });
    return promise;
  }, []);
  const finish = (accepted: boolean) => {
    resolveRef.current?.(accepted);
    resolveRef.current = null;
    setRequest(null);
  };
  return {
    confirm,
    confirmation:
      request === null ? null : (
        <Dialog title={request.message} onDismiss={() => finish(false)} className="dialog-confirmation">
          <p>当前未保存的编辑将丢失。</p>
          <div className="dialog-actions">
            <button type="button" className="btn" onClick={() => finish(false)}>
              取消
            </button>
            <button type="button" className="btn btn-danger" onClick={() => finish(true)}>
              {request.label}
            </button>
          </div>
        </Dialog>
      ),
  };
}

export function useEditorDismiss(_dirty: boolean, busy: boolean, onClose: () => void) {
  function dismiss() {
    if (busy) return;
    onClose();
  }
  return {
    dismiss,
    protection: null,
  };
}
