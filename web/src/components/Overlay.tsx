import type { ReactNode } from 'react';
import { Dialog as BaseDialog } from '@base-ui/react/dialog';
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

export function useUnsavedChanges(_dirty: boolean) {
  return null;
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
