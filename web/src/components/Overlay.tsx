import type { ReactNode } from 'react';
import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { ErrorBanner } from './Feedback';
import { Icon } from './Icon';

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
  confirmLabel = '确认',
  busyLabel = '处理中…',
  cancelLabel = '取消',
  tone = 'danger',
  busy = false,
  error,
  children,
  onConfirm,
  onCancel,
}: {
  title: string;
  description?: ReactNode;
  confirmLabel?: string;
  busyLabel?: string;
  cancelLabel?: string;
  tone?: 'danger' | 'primary';
  busy?: boolean;
  error?: unknown;
  children?: ReactNode;
  onConfirm: () => void | Promise<void>;
  onCancel: () => void;
}) {
  return (
    <Dialog title={title} size="compact" onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        {description ? <p className="muted">{description}</p> : null}
        {children}
        {error ? <ErrorBanner error={error} /> : null}
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={onCancel}>
            {cancelLabel}
          </button>
          <button
            type="button"
            className={`btn ${tone === 'danger' ? 'btn-danger' : 'btn-primary'}`}
            disabled={busy}
            onClick={() => void onConfirm()}
          >
            {busy ? busyLabel : confirmLabel}
          </button>
        </div>
      </div>
    </Dialog>
  );
}
