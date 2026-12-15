import { useEffect, useState } from 'react';
import type { ReactNode } from 'react';
import { Icon } from './Icon';
import type { IconName } from './Icon';

export function CopyButton({ value, label = '复制' }: { value: string; label?: string }) {
  const [state, setState] = useState<'idle' | 'copied' | 'failed'>('idle');
  useEffect(() => {
    if (state === 'idle') return;
    const timer = window.setTimeout(() => setState('idle'), 2000);
    return () => window.clearTimeout(timer);
  }, [state]);

  return (
    <button
      type="button"
      className={`btn btn-ghost btn-small ${state === 'failed' ? '' : 'btn-icon-only'}`.trim()}
      aria-label={state === 'failed' ? '复制失败，请手动复制' : state === 'copied' ? '已复制' : label}
      title={state === 'failed' ? '复制失败，请手动复制' : state === 'copied' ? '已复制' : label}
      onClick={async (event) => {
        event.stopPropagation();
        try {
          await navigator.clipboard.writeText(value);
          setState('copied');
        } catch {
          setState('failed');
        }
      }}
    >
      <Icon name={state === 'copied' ? 'check' : state === 'failed' ? 'alert' : 'copy'} size={14} />
      <span className={state === 'failed' ? undefined : 'sr-only'} role="status">
        {state === 'failed' ? '复制失败，请手动复制' : state === 'copied' ? '已复制' : ''}
      </span>
    </button>
  );
}

/**
 * Unified single-click action button with built-in busy spinner state (zero extra confirmation clicks).
 */
export function ActionButton({
  label,
  busyLabel = '处理中…',
  icon,
  tone = 'danger',
  size = 'small',
  variant = 'ghost',
  disabled = false,
  busy = false,
  ariaLabel,
  title,
  onClick,
}: {
  label: ReactNode;
  busyLabel?: string;
  icon?: IconName;
  tone?: 'danger' | 'primary';
  size?: 'small' | 'default';
  variant?: 'default' | 'ghost' | 'danger';
  disabled?: boolean;
  busy?: boolean;
  ariaLabel?: string;
  title?: string;
  onClick: () => void | Promise<void>;
}) {
  const sizeClass = size === 'small' ? ' btn-small' : '';
  const baseClass =
    variant === 'danger'
      ? 'btn btn-danger'
      : variant === 'ghost'
        ? tone === 'danger'
          ? 'btn btn-danger-ghost'
          : 'btn btn-ghost'
        : 'btn';

  return (
    <button
      type="button"
      className={`${baseClass}${sizeClass}`}
      disabled={disabled || busy}
      aria-label={ariaLabel}
      title={title}
      onClick={() => {
        if (!disabled && !busy) void onClick();
      }}
    >
      {busy ? (
        <Icon name="spinner" size={size === 'small' ? 13 : 14} className="spin" />
      ) : icon ? (
        <Icon name={icon} size={size === 'small' ? 14 : 15} />
      ) : null}
      {busy ? busyLabel : label}
    </button>
  );
}
