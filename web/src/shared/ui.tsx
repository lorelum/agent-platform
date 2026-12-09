import type { ComponentPropsWithoutRef, ReactNode } from 'react';
import { PasswordVisibilityIcon } from './PasswordVisibilityIcon';
import { lazy, Suspense, useCallback, useEffect, useRef, useState } from 'react';
import { useBlocker } from 'react-router-dom';
import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { Select } from '@base-ui/react/select';
import { Combobox } from '@base-ui/react/combobox';
import { Switch as BaseSwitch } from '@base-ui/react/switch';
import {
  WarningCircle,
  PlayCircle,
  PauseCircle,
  CircleNotch,
  CheckCircle,
  MinusCircle,
  XCircle,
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
  ComputerTower,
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
  FadersHorizontal,
  BookBookmark,
  Scroll,
  CubeFocus,
  TerminalWindow,
  IdentificationBadge,
  UsersThree,
  SidebarSimple,
  Robot,
  SealCheck,
  Wrench,
  Graph,
  Queue,
  ClockCounterClockwise,
  GitFork,
} from '@phosphor-icons/react';
import type { IconWeight } from '@phosphor-icons/react';
import type { YamlEditorProps } from './YamlEditor';
import { ApiError } from '../api/client';

export function ErrorBanner({ error }: { error: unknown }) {
  if (error == null) return null;
  const message = error instanceof Error ? error.message : String(error);
  const verbose = message.length > 80 || message.includes('\n');
  const firstLine = verbose ? message.trim().split('\n', 1)[0] : message;
  const diagnostics = error instanceof ApiError ? [error.code, error.traceId].filter(Boolean).join(' · ') : '';
  return (
    <div className="banner banner-error" role="alert">
      <Icon name="alert" />
      <div>
        <div>{firstLine.length > 80 ? `${firstLine.slice(0, 80)}…` : firstLine || '操作失败'}</div>
        {verbose || diagnostics ? (
          <details className="error-details">
            <summary>错误详情</summary>
            {verbose && <div>{message}</div>}
            <span>
              {diagnostics}
            </span>
          </details>
        ) : null}
      </div>
    </div>
  );
}
export function PasswordInput({ disabled, ...props }: Omit<ComponentPropsWithoutRef<'input'>, 'type'>) {
  const [visible, setVisible] = useState(false);
  const label = visible ? '隐藏密码' : '显示密码';
  return <div className="password-input" onBlur={(event) => {
    if (!event.currentTarget.contains(event.relatedTarget)) setVisible(false);
  }}>
    <input {...props} type={visible ? 'text' : 'password'} disabled={disabled} />
    <button className="btn btn-ghost btn-icon-only password-input-toggle" type="button"
      aria-label={label} aria-pressed={visible} title={label} disabled={disabled}
      onClick={() => setVisible((shown) => !shown)}>
      <PasswordVisibilityIcon visible={visible} />
    </button>
  </div>;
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

export function ToggleSwitch({ label, checked, onCheckedChange, disabled = false }: {
  label: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
  disabled?: boolean;
}) {
  return (
    <div className="switch-field">
      <span>{label}</span>
      <BaseSwitch.Root className="switch-control" aria-label={label} checked={checked} onCheckedChange={onCheckedChange} disabled={disabled}>
        <BaseSwitch.Thumb className="switch-thumb" />
      </BaseSwitch.Root>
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
  dispatched: '执行中',
  completed: '已完成',
  superseded: '已替代',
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
  const tone = ['running', 'healthy', 'ok', 'synced', 'activated', 'succeeded', 'completed'].includes(value)
    ? 'ok'
    : ['failed', 'upstream-error'].includes(value)
      ? 'error'
      : ['partial', 'unknown', 'unavailable', 'reconnecting'].includes(value)
        ? 'warn'
        : ['creating', 'connecting', 'applying', 'activating', 'pending', 'accepted', 'dispatched'].includes(value)
          ? 'info'
          : 'neutral';
  const StatusIcon = value === 'running' ? PlayCircle
    : value === 'released' ? PauseCircle
      : value === 'healthy' ? PlugsConnected
        : tone === 'ok' ? CheckCircle
          : tone === 'error' ? XCircle
            : tone === 'warn' ? WarningCircle
              : tone === 'info' || value === '探测中' ? CircleNotch
                : MinusCircle;
  return (
    <span className={`badge badge-${tone}`}>
      <StatusIcon size={14} weight="regular" className="status-icon" aria-hidden="true" />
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

export function SelectMenu({
  value,
  options,
  onChange,
  placeholder = '请选择',
  ariaLabel,
  className = '',
  popupClassName = '',
  searchable = false,
  searchPlaceholder = '搜索…',
  emptyText = '无匹配项',
  disabled = false,
  icon,
}: {
  value: string;
  options: SelectOption[];
  onChange: (value: string) => void;
  placeholder?: string;
  ariaLabel: string;
  className?: string;
  popupClassName?: string;
  searchable?: boolean;
  searchPlaceholder?: string;
  emptyText?: string;
  disabled?: boolean;
  icon?: IconName;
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
          <span className="select-value">{icon ? <Icon name={icon} size={18} /> : null}<span>{selected ? text(selected) : placeholder}</span></span>
          <Icon name="chevron-down" size={14} />
        </Combobox.Trigger>
        <Combobox.Portal>
          <Combobox.Positioner sideOffset={6} className="picker-positioner">
            <Combobox.Popup className={`picker-popup ${popupClassName}`}>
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
                    <Combobox.ItemIndicator className="picker-check">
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
        <span className="select-value">{icon ? <Icon name={icon} size={18} /> : null}<span>{selected ? text(selected) : placeholder}</span></span>
        <Select.Icon>
          <Icon name="chevron-down" size={14} />
        </Select.Icon>
      </Select.Trigger>
      <Select.Portal>
        <Select.Positioner sideOffset={6} alignItemWithTrigger={false} className="picker-positioner">
          <Select.Popup className={`picker-popup ${popupClassName}`}>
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
                  <Select.ItemIndicator className="picker-check">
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
  className = '',
}: {
  title: string;
  onDismiss: () => void;
  children: ReactNode;
  dismissDisabled?: boolean;
  wide?: boolean;
  className?: string;
}) {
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
          className={`dialog${wide ? ' dialog-wide' : ''} ${className}`}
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
    <div className={icon === 'search' ? 'empty-state empty-search' : 'empty-state'}>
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
      className={`btn btn-ghost ${state === 'failed' ? 'btn-small' : 'btn-icon-only'}`}
      aria-label={state === 'failed' ? '复制失败，请手动复制' : state === 'copied' ? '已复制' : label}
      title={state === 'failed' ? '复制失败，请手动复制' : state === 'copied' ? '已复制' : label}
      onClick={async () => {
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
  return blocker.state === 'blocked' ? (
    <Dialog title="放弃未保存的更改？" onDismiss={() => blocker.reset()} className="dialog-confirmation">
      <p>离开后，本次未保存的编辑将丢失。</p>
      <div className="dialog-actions">
        <button type="button" className="btn" onClick={() => blocker.reset()}>继续编辑</button>
        <button type="button" className="btn btn-danger" onClick={() => blocker.proceed()}>放弃更改并离开</button>
      </div>
    </Dialog>
  ) : null;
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
    confirmation: request === null ? null : (
      <Dialog title={request.message} onDismiss={() => finish(false)} className="dialog-confirmation">
        <p>当前未保存的编辑将丢失。</p>
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={() => finish(false)}>取消</button>
          <button type="button" className="btn btn-danger" onClick={() => finish(true)}>{request.label}</button>
        </div>
      </Dialog>
    ),
  };
}

export function useEditorDismiss(dirty: boolean, busy: boolean, onClose: () => void) {
  const unsavedChanges = useUnsavedChanges(dirty && !busy);
  const { confirm, confirmation } = useConfirmation();
  async function dismiss() {
    if (busy) return;
    if (!dirty || await confirm('放弃未保存的更改？')) onClose();
  }
  return { dismiss: () => { void dismiss(); }, protection: <>{unsavedChanges}{confirmation}</> };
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
  network: Graph,
  mcp: PlugsConnected,
  plus: Plus,
  power: Power,
  refresh: ArrowClockwise,
  search: MagnifyingGlass,
  server: ComputerTower,
  trash: Trash,
  x: X,
  copy: Copy,
  menu: List,
  'sidebar-left': SidebarSimple,
  'sidebar-right': SidebarSimple,
  sun: Sun,
  moon: Moon,
  desktop: Desktop,
  package: Package,
  code: Code,
  external: ArrowSquareOut,
  settings: FadersHorizontal,
  user: IdentificationBadge,
  users: UsersThree,
  skill: BookBookmark,
  tool: Wrench,
  instructions: Scroll,
  layers: CubeFocus,
  terminal: TerminalWindow,
  jobs: Queue,
  agent: Robot,
  'official-agent': SealCheck,
  history: ClockCounterClockwise,
  derive: GitFork,
};
export type IconName = keyof typeof ICONS;
export function Icon({
  name,
  size = 16,
  weight = 'regular',
  className = '',
}: {
  name: IconName;
  size?: number;
  weight?: IconWeight;
  className?: string;
}) {
  const Component = ICONS[name];
  return (
    <Component
      size={size}
      weight={weight}
      mirrored={name === 'sidebar-right'}
      className={`icon ${className}`}
      aria-hidden="true"
    />
  );
}
