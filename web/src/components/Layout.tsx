import type { ReactNode } from 'react';
import { useState } from 'react';
import { Link } from 'react-router-dom';
import { Icon } from './Icon';
import type { IconName } from './Icon';

export function PageShell({
  width = 'default',
  className = '',
  children,
}: {
  width?: 'default' | 'narrow' | 'full';
  className?: string;
  children: ReactNode;
}) {
  const widthClass = width === 'narrow' ? ' page-narrow' : width === 'full' ? ' page-full' : '';
  return <div className={`page${widthClass} ${className}`.trim()}>{children}</div>;
}

export function PageHeader({
  title,
  subtitle,
  backTo,
  backLabel,
  badge,
  actions,
}: {
  title: ReactNode;
  subtitle?: ReactNode;
  backTo?: string;
  backLabel?: string;
  badge?: ReactNode;
  actions?: ReactNode;
}) {
  return (
    <header className="page-head">
      <div className="page-head-main">
        {backTo ? (
          <Link to={backTo} className="page-back">
            <Icon name="arrow-left" size={14} />
            {backLabel ?? '返回'}
          </Link>
        ) : null}
        <div className="page-head-title-row">
          <h2>{title}</h2>
          {badge}
        </div>
        {subtitle ? <p className="page-subtitle">{subtitle}</p> : null}
      </div>
      {actions ? <div className="page-actions">{actions}</div> : null}
    </header>
  );
}

export function SectionCard({
  title,
  description,
  actions,
  tone = 'elevated',
  compact = false,
  flush = false,
  className = '',
  children,
}: {
  title?: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
  tone?: 'elevated' | 'subtle';
  compact?: boolean;
  flush?: boolean;
  className?: string;
  children: ReactNode;
}) {
  const classes = [
    tone === 'subtle' ? 'card-subtle' : 'card',
    compact ? 'card-compact' : '',
    flush ? 'card-flush' : '',
    className,
  ]
    .filter(Boolean)
    .join(' ');
  return (
    <section className={classes}>
      {title || actions ? (
        <div className="card-header">
          <div className="card-header-main">
            {title ? <h3 className="card-title">{title}</h3> : null}
            {description ? <p className="card-desc">{description}</p> : null}
          </div>
          {actions ? <div className="row">{actions}</div> : null}
        </div>
      ) : null}
      {children}
    </section>
  );
}

export function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="field">
      <div className="field-label">{label}</div>
      <div className="field-value">{children}</div>
    </div>
  );
}

export function Disclosure({
  title,
  summaryMeta,
  defaultOpen = false,
  open: controlledOpen,
  onOpenChange,
  variant = 'section',
  children,
}: {
  title: ReactNode;
  summaryMeta?: ReactNode;
  defaultOpen?: boolean;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  variant?: 'section' | 'inline';
  children: ReactNode;
}) {
  const [internalOpen, setInternalOpen] = useState(defaultOpen);
  const open = controlledOpen ?? internalOpen;
  const toggle = () => {
    const next = !open;
    if (controlledOpen === undefined) setInternalOpen(next);
    onOpenChange?.(next);
  };
  return (
    <div
      className={`disclosure${variant === 'inline' ? ' disclosure-inline' : ''}`}
      data-open={open ? 'true' : 'false'}
    >
      <button type="button" className="disclosure-trigger" aria-expanded={open} onClick={toggle}>
        <span className="row" style={{ gap: 8 }}>
          <span>{title}</span>
          {summaryMeta ? <span className="muted small">{summaryMeta}</span> : null}
        </span>
        <Icon name="chevron-down" size={14} className="disclosure-chevron" />
      </button>
      {open ? <div className="disclosure-content">{children}</div> : null}
    </div>
  );
}

export function EmptyState({
  icon,
  compact = false,
  children,
}: {
  icon: IconName;
  compact?: boolean;
  children: ReactNode;
}) {
  return (
    <div className={`empty-state${compact ? ' empty-state-compact' : ''}`}>
      {compact ? (
        <div className="empty-state-icon" aria-hidden="true">
          <Icon name={icon} size={20} />
        </div>
      ) : (
        <div className="empty-state-deck" aria-hidden="true">
          <div className="empty-ghost-card is-back-left">
            <span className="empty-ghost-dot" />
            <span className="empty-ghost-lines">
              <span className="empty-ghost-bar is-lg" />
              <span className="empty-ghost-bar is-sm" />
            </span>
          </div>
          <div className="empty-ghost-card is-back-right">
            <span className="empty-ghost-dot" />
            <span className="empty-ghost-lines">
              <span className="empty-ghost-bar is-md" />
              <span className="empty-ghost-bar is-sm" />
            </span>
          </div>
          <div className="empty-ghost-card is-front">
            <span className="empty-state-icon">
              <Icon name={icon} size={20} weight="duotone" />
            </span>
            <span className="empty-ghost-lines">
              <span className="empty-ghost-bar is-lg" />
              <span className="empty-ghost-bar is-md" />
            </span>
            <span className="empty-ghost-pill" />
          </div>
        </div>
      )}
      <div className="empty-state-content">{children}</div>
    </div>
  );
}

export function Loading({ label = '加载中…' }: { label?: string }) {
  return (
    <div className="loading" role="status">
      <span className="skeleton" />
      <span className="skeleton" />
      <span className="sr-only">{label}</span>
    </div>
  );
}
