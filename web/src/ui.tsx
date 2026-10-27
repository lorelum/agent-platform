import type { ReactNode } from 'react';
import { lazy, Suspense, useEffect, useState } from 'react';
import { useBlocker } from 'react-router-dom';
import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { Select } from '@base-ui/react/select';
import { Combobox } from '@base-ui/react/combobox';
import {
  WarningCircle,
  ArrowLeft,
  ArrowRight,
  Check,
  CaretDown,
  DownloadSimple,
  UploadSimple,
  PencilSimple,
  Funnel,
  SignOut,
  PlugsConnected,
  Plus,
  Power,
  ArrowClockwise,
  MagnifyingGlass,
  HardDrives,
  Trash,
  X,
  Copy,
  List,
  Sun,
  Moon,
  Desktop,
  Package,
  Code,
  ArrowSquareOut,
} from '@phosphor-icons/react';
import type { YamlEditorProps } from './YamlEditor';
import { ApiError } from './api/client';

export function ErrorBanner({ error }: { error: unknown }) {
  if (error == null) return null;
  return (
    <div className="banner banner-error" role="alert">
      <Icon name="alert" />
      <div>
        <div>{error instanceof Error ? error.message : String(error)}</div>
        {error instanceof ApiError && (error.code || error.traceId) ? (
          <details className="error-details">
            <summary>错误详情</summary>
            <span>
              {error.code} {error.traceId}
            </span>
          </details>
        ) : null}
      </div>
    </div>
  );
}
export function InfoBanner({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="banner banner-info" role="status">
      <Icon name="check" />
      <div>
        <strong>{title}</strong>
        {children}
      </div>
    </div>
  );
}
const STATUS_LABELS: Record<string, string> = {
  running: '运行中',
  creating: '准备中',
  released: '已释放',
  deleting: '删除中',
  failed: '失败',
  healthy: '已连接',
  ok: '正常',
  'upstream-error': '上游异常',
  synced: '已同步',
  pending: '处理中',
  accepted: '已受理',
  connecting: '连接中',
  reconnecting: '重连中',
  unavailable: '不可用',
  unregistered: '未连接',
  cached: '缓存',
  image_pull_backoff: '镜像拉取失败',
  quota_exceeded: '资源配额不足',
  pvc_conflict: '存储卷冲突',
  ready_timeout: '等待就绪超时',
  object_missing: '对象缺失',
  spec_drift: '规格漂移',
  runtime_unavailable: '运维连接不可用',
  provision_failed: '供给失败',
  auth_rejected: '认证被拒绝',
  version_mismatch: '版本不匹配',
  deadline: '请求超时',
  dial_refused: '连接被拒绝',
  none: '未应用',
  activating: '应用中',
  applying: '应用中',
  activated: '已完成',
  partial: '部分失败',
  unknown: '结果未知',
  succeeded: '已完成',
  skipped: '未执行',
};
export function statusLabel(value: string) {
  return STATUS_LABELS[value] ?? value;
}
export function StatusBadge({ value }: { value: string }) {
  const tone = ['running', 'healthy', 'ok', 'synced', 'activated', 'succeeded'].includes(value)
    ? 'ok'
    : ['failed', 'upstream-error'].includes(value)
      ? 'error'
      : ['partial', 'unknown', 'unavailable', 'reconnecting'].includes(value)
        ? 'warn'
        : ['creating', 'connecting', 'applying', 'activating', 'pending', 'accepted'].includes(value)
          ? 'info'
          : 'neutral';
  return (
    <span className={`badge badge-${tone}`}>
      <span className="status-dot" />
      {statusLabel(value)}
    </span>
  );
}
export type SelectOption = {
  value: string;
  label: ReactNode;
  triggerLabel?: string;
  searchText?: string;
  note?: ReactNode;
  disabled?: boolean;
};
export function MultiSelectMenu({ value, options, onChange, ariaLabel }: {
  value: string[];
  options: SelectOption[];
  onChange: (value: string[]) => void;
  ariaLabel: string;
}) {
  return (
    <Select.Root multiple value={value} onValueChange={onChange} items={options}>
      <Select.Trigger className="select-trigger select-multiple" aria-label={ariaLabel}>
        <span className="selection-chips">
          {value.length ? value.map((item) => <span className="selection-chip" key={item}>{item}</span>) : '未选择'}
        </span>
        <Select.Icon><Icon name="chevron-down" size={14} /></Select.Icon>
      </Select.Trigger>
      <Select.Portal>
        <Select.Positioner sideOffset={6} alignItemWithTrigger={false} className="picker-positioner">
          <Select.Popup className="picker-popup">
            <Select.List>
              {options.map((option) => (
                <Select.Item key={option.value} value={option.value} className="picker-option">
                  <Select.ItemText>{option.label}</Select.ItemText>
                  <Select.ItemIndicator><Icon name="check" size={14} /></Select.ItemIndicator>
                </Select.Item>
              ))}
            </Select.List>
          </Select.Popup>
        </Select.Positioner>
      </Select.Portal>
    </Select.Root>
  );
}

export function SelectMenu({
  value,
  options,
  onChange,
  placeholder = '请选择',
  ariaLabel,
  className = '',
  searchable = false,
  searchPlaceholder = '搜索…',
  emptyText = '无匹配项',
  disabled = false,
}: {
  value: string;
  options: SelectOption[];
  onChange: (value: string) => void;
  placeholder?: string;
  ariaLabel: string;
  className?: string;
  searchable?: boolean;
  searchPlaceholder?: string;
  emptyText?: string;
  disabled?: boolean;
}) {
  const selected = options.find((option) => option.value === value);
  const text = (option: SelectOption) =>
    option.triggerLabel ?? (typeof option.label === 'string' ? option.label : option.value);
  if (searchable)
    return (
      <Combobox.Root
        items={options}
        value={selected ?? null}
        disabled={disabled}
        itemToStringLabel={text}
        filter={(item, query) =>
          (item.searchText ?? text(item)).toLocaleLowerCase().includes(query.trim().toLocaleLowerCase())
        }
        isItemEqualToValue={(a, b) => a.value === b.value}
        onValueChange={(option) => {
          if (option && !option.disabled) onChange(option.value);
        }}
      >
        <Combobox.Trigger className={`select-trigger ${className}`} aria-label={ariaLabel}>
          <span>{selected ? text(selected) : placeholder}</span>
          <Icon name="chevron-down" size={14} />
        </Combobox.Trigger>
        <Combobox.Portal>
          <Combobox.Positioner sideOffset={6} className="picker-positioner">
            <Combobox.Popup className="picker-popup">
              <Combobox.Input
                className="picker-search"
                placeholder={searchPlaceholder}
                aria-label={`搜索${ariaLabel}`}
              />
              <Combobox.Empty className="picker-empty">{emptyText}</Combobox.Empty>
              <Combobox.List>
                {(option: SelectOption) => (
                  <Combobox.Item
                    key={option.value}
                    value={option}
                    disabled={option.disabled}
                    className="picker-option"
                  >
                    <span>{option.label}</span>
                    {option.note ? <small>{option.note}</small> : null}
                    <Combobox.ItemIndicator>
                      <Icon name="check" size={14} />
                    </Combobox.ItemIndicator>
                  </Combobox.Item>
                )}
              </Combobox.List>
            </Combobox.Popup>
          </Combobox.Positioner>
        </Combobox.Portal>
      </Combobox.Root>
    );
  return (
    <Select.Root
      value={value}
      onValueChange={(next) => {
        if (next !== null) onChange(next);
      }}
      items={options}
      disabled={disabled}
    >
      <Select.Trigger className={`select-trigger ${className}`} aria-label={ariaLabel}>
        <span>{selected ? text(selected) : placeholder}</span>
        <Select.Icon>
          <Icon name="chevron-down" size={14} />
        </Select.Icon>
      </Select.Trigger>
      <Select.Portal>
        <Select.Positioner sideOffset={6} alignItemWithTrigger={false} className="picker-positioner">
          <Select.Popup className="picker-popup">
            <Select.List>
              {options.map((option) => (
                <Select.Item
                  key={option.value}
                  value={option.value}
                  disabled={option.disabled}
                  className="picker-option"
                >
                  <Select.ItemText>{option.label}</Select.ItemText>
                  {option.note ? <small>{option.note}</small> : null}
                  <Select.ItemIndicator>
                    <Icon name="check" size={14} />
                  </Select.ItemIndicator>
                </Select.Item>
              ))}
            </Select.List>
          </Select.Popup>
        </Select.Positioner>
      </Select.Portal>
    </Select.Root>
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
export function Dialog({
  title,
  onDismiss,
  children,
  dismissDisabled = false,
  wide = false,
}: {
  title: string;
  onDismiss: () => void;
  children: ReactNode;
  dismissDisabled?: boolean;
  wide?: boolean;
}) {
  return (
    <BaseDialog.Root
      open
      onOpenChange={(open) => {
        if (!open && !dismissDisabled) onDismiss();
      }}
    >
      <BaseDialog.Portal>
        <BaseDialog.Backdrop className="dialog-overlay" />
        <BaseDialog.Popup
          className={`dialog${wide ? ' dialog-wide' : ''}`}
          aria-describedby={undefined}
          aria-busy={dismissDisabled}
        >
          <div className="dialog-header">
            <BaseDialog.Title>{title}</BaseDialog.Title>
            <button
              type="button"
              className="btn btn-ghost btn-icon-only"
              onClick={onDismiss}
              disabled={dismissDisabled}
              aria-label="关闭"
            >
              <Icon name="x" />
            </button>
          </div>
          <div className="dialog-body">{children}</div>
        </BaseDialog.Popup>
      </BaseDialog.Portal>
    </BaseDialog.Root>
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
export function EmptyState({ icon, children }: { icon: IconName; children: ReactNode }) {
  return (
    <div className="empty-state">
      <div className="empty-state-icon" aria-hidden="true">
        <Icon name={icon} size={22} />
      </div>
      {children}
    </div>
  );
}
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
      className="btn btn-ghost btn-icon-only"
      aria-label={state === 'copied' ? '已复制' : label}
      title={state === 'failed' ? '复制失败，请手动复制' : state === 'copied' ? '已复制' : label}
      onClick={() => {
        void navigator.clipboard.writeText(value).then(
          () => setState('copied'),
          () => setState('failed'),
        );
      }}
    >
      <Icon name={state === 'copied' ? 'check' : state === 'failed' ? 'alert' : 'copy'} size={14} />
      <span className="sr-only" role="status">
        {state === 'failed' ? '复制失败，请手动复制' : state === 'copied' ? '已复制' : ''}
      </span>
    </button>
  );
}
const DocumentEditor = lazy(() => import('./YamlEditor'));
export function YamlEditor(props: YamlEditorProps) {
  return (
    <Suspense fallback={<Loading label="加载编辑器…" />}>
      <DocumentEditor {...props} />
    </Suspense>
  );
}
export function useUnsavedChanges(dirty: boolean) {
  const blocker = useBlocker(
    ({ currentLocation, nextLocation }) => dirty && (
      currentLocation.pathname !== nextLocation.pathname || currentLocation.search !== nextLocation.search
    ),
  );
  useEffect(() => {
    if (!dirty) return;
    const beforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
    };
    window.addEventListener('beforeunload', beforeUnload);
    return () => window.removeEventListener('beforeunload', beforeUnload);
  }, [dirty]);
  useEffect(() => {
    if (blocker.state === 'blocked') {
      if (window.confirm('放弃未保存的更改？')) blocker.proceed();
      else blocker.reset();
    }
  }, [blocker]);
}
const ICONS = {
  alert: WarningCircle,
  'arrow-left': ArrowLeft,
  'arrow-right': ArrowRight,
  check: Check,
  'chevron-down': CaretDown,
  download: DownloadSimple,
  upload: UploadSimple,
  edit: PencilSimple,
  filter: Funnel,
  'log-out': SignOut,
  network: PlugsConnected,
  plus: Plus,
  power: Power,
  refresh: ArrowClockwise,
  search: MagnifyingGlass,
  server: HardDrives,
  trash: Trash,
  x: X,
  copy: Copy,
  menu: List,
  sun: Sun,
  moon: Moon,
  desktop: Desktop,
  package: Package,
  code: Code,
  external: ArrowSquareOut,
};
export type IconName = keyof typeof ICONS;
export function Icon({
  name,
  size = 16,
  className = '',
}: {
  name: IconName;
  size?: number;
  className?: string;
}) {
  const Component = ICONS[name];
  return (
    <Component
      size={name === 'refresh' ? Math.max(size, 18) : size}
      weight={name === 'refresh' ? 'bold' : 'regular'}
      className={`icon ${className}`}
      aria-hidden="true"
    />
  );
}
