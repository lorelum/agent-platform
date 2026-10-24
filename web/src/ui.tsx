// 共享小组件（手写样式，无 UI 组件库——#137 最小依赖）。
import { useCallback, useEffect, useId, useRef, useState, type KeyboardEvent, type ReactNode, type RefObject } from 'react';
import { createPortal } from 'react-dom';
import { ApiError } from './api/client';

/** 结构化错误横幅：ApiError 展示可诊断信息；其它错误也不静默。 */
export function ErrorBanner({ error }: { error: unknown }) {
  if (error === null || error === undefined) return null;
  if (error instanceof ApiError) {
    const title = error.status === 0 ? '网络请求失败' : `请求失败 · ${error.status}`;
    return (
      <div className="banner banner-error" role="alert">
        <div className="banner-title banner-title-icon"><Icon name="alert" size={15} />
          {title}
          {error.code ? ` · ${error.code}` : ''}
        </div>
        <div>{error.message}</div>
        {error.traceId ? <div className="banner-meta">traceId: {error.traceId}</div> : null}
      </div>
    );
  }
  return (
    <div className="banner banner-error" role="alert">
      <div className="banner-title banner-title-icon"><Icon name="alert" size={15} /> 操作失败</div>
      <div>{error instanceof Error ? error.message : String(error)}</div>
    </div>
  );
}

/** 受理/成功类提示横幅（202 受理制展示“已受理”，不冒充已完成）。 */
export function InfoBanner({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="banner banner-info" role="status">
      <div className="banner-title banner-title-icon"><Icon name="check" size={15} /> {title}</div>
      {children}
    </div>
  );
}

/** 状态徽章：接口值保持原样，用户看到更容易理解的中文。 */
export function StatusBadge({ value }: { value: string }) {
  const tone = STATUS_TONES[value] ?? 'neutral';
  return <span className={`badge badge-${tone}`}>{statusLabel(value)}</span>;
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
  activated: 'ok',
  succeeded: 'ok',
  applying: 'info',
  partial: 'warn',
  unknown: 'warn',
};

const STATUS_LABELS: Record<string, string> = {
  running: '运行中',
  creating: '准备中',
  released: '已释放',
  // deleting 是瞬态（purge 执行中/失败残留，ADR 0013）——容器行随 purge
  // 删除，列表不会长期保留；文案用「删除中」。
  deleting: '删除中',
  failed: '失败',
  healthy: '健康',
  ok: '正常',
  'upstream-error': '上游异常',
  synced: '已同步',
  pending: '处理中',
  accepted: '已受理',
  connecting: '连接中',
  reconnecting: '重连中',
  unavailable: '不可用',
  unregistered: '未注册',
  cached: '缓存',
  image_pull_backoff: '镜像拉取失败',
  quota_exceeded: '资源配额不足',
  pvc_conflict: '存储卷冲突',
  ready_timeout: '等待就绪超时',
  object_missing: '对象不存在',
  spec_drift: '对象规格漂移',
  runtime_unavailable: '运行时不可用',
  provision_failed: '供给失败',
  auth_rejected: '认证被拒绝',
  version_mismatch: '版本不匹配',
  deadline: '请求超时',
  dial_refused: '连接被拒绝',
  none: '未应用',
  applying: '应用中',
  activated: '已完成',
  partial: '部分失败',
  unknown: '未知',
  succeeded: '成功',
  skipped: '未执行',
};

export function statusLabel(value: string): string {
  return STATUS_LABELS[value] ?? value;
}


/**
 * 浮层定位 hook：面板经 portal 挂到 body，以 fixed 定位锚在 trigger 下方——
 * absolute 面板会被祖先 overflow 裁剪（对话框、表格行）或被后续行盖住。
 * 约定一律向下展开（不混用向上弹出，避免同类控件方向不一致）；
 * 高度压在视口剩余空间内，滚动/resize 时跟随 trigger 重定位。
 */
export function useFloatingPanel(
  open: boolean,
  triggerRef: RefObject<HTMLElement | null>,
): {
  panelRef: RefObject<HTMLDivElement | null>;
  panelPos: { left: number; top: number; minWidth: number; maxHeight: number } | null;
} {
  const panelRef = useRef<HTMLDivElement>(null);
  const [panelPos, setPanelPos] = useState<{ left: number; top: number; minWidth: number; maxHeight: number } | null>(null);

  const place = useCallback(() => {
    const trigger = triggerRef.current;
    if (!trigger) return;
    const rect = trigger.getBoundingClientRect();
    const gap = 6;
    setPanelPos({
      left: Math.min(rect.left, Math.max(8, window.innerWidth - 8 - Math.max(rect.width, 260))),
      top: rect.bottom + gap,
      minWidth: rect.width,
      maxHeight: Math.max(140, window.innerHeight - rect.bottom - gap - 8),
    });
  }, [triggerRef]);

  useEffect(() => {
    if (!open) {
      setPanelPos(null);
      return undefined;
    }
    place();
    const onMove = () => place();
    window.addEventListener('scroll', onMove, true);
    window.addEventListener('resize', onMove);
    return () => {
      window.removeEventListener('scroll', onMove, true);
      window.removeEventListener('resize', onMove);
    };
  }, [open, place]);

  return { panelRef, panelPos };
}

/**
 * 浮层关闭行为：点击 trigger/面板之外关闭；Escape 关闭并在 document 阶段
 * stopPropagation——不拦下冒泡会继续触发宿主 Dialog 的 Escape（同一条冒泡链），
 * 变成"关面板连对话框一起关"。
 */
export function useDismissPanel(
  open: boolean,
  onClose: () => void,
  keepRefs: Array<RefObject<HTMLElement | null>>,
): void {
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const keepRefsRef = useRef(keepRefs);
  keepRefsRef.current = keepRefs;

  useEffect(() => {
    if (!open) return undefined;
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as Node;
      if (keepRefsRef.current.some((ref) => ref.current?.contains(target))) return;
      onCloseRef.current();
    };
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.stopPropagation();
      onCloseRef.current();
    };
    document.addEventListener('pointerdown', onPointerDown);
    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('pointerdown', onPointerDown);
      document.removeEventListener('keydown', onKeyDown);
    };
  }, [open]);
}

export type SelectOption = {
  value: string;
  /** 选项主内容（支持富排版：名称 + 次要信息 + 状态等）。 */
  label: ReactNode;
  /** 触发器收起时的摘要文本；label 非字符串时必填，缺省回退 value。 */
  triggerLabel?: string;
  /** 搜索过滤键（searchable 面板用）；缺省取 triggerLabel / 字符串 label。 */
  searchText?: string;
  /** 选项行尾注记（状态等次要信息，右对齐弱化显示）。 */
  note?: ReactNode;
  disabled?: boolean;
};

/**
 * 自绘下拉菜单：原生 select 的选项面板由浏览器/系统接管，无法稳定统一样式，
 * 且 Windows 展开时会放大背景图层。这里仅用于少量管理台选择，不引入组件库。
 */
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
  const [open, setOpen] = useState(false);
  const [keyword, setKeyword] = useState('');
  const rootRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const selectedIndex = options.findIndex((option) => option.value === value);
  const selected = selectedIndex >= 0 ? options[selectedIndex] : undefined;

  const { panelRef, panelPos } = useFloatingPanel(open, triggerRef);
  useDismissPanel(
    open,
    () => {
      setOpen(false);
      triggerRef.current?.focus();
    },
    [rootRef, panelRef],
  );

  function choose(option: SelectOption) {
    if (option.disabled) return;
    onChange(option.value);
    setOpen(false);
    triggerRef.current?.focus();
  }

  function optionText(option: SelectOption): string {
    if (option.searchText !== undefined) return option.searchText;
    if (option.triggerLabel !== undefined) return option.triggerLabel;
    return typeof option.label === 'string' ? option.label : option.value;
  }

  const keywordTrimmed = keyword.trim().toLowerCase();
  const visibleOptions =
    keywordTrimmed === ''
      ? options
      : options.filter((option) => optionText(option).toLowerCase().includes(keywordTrimmed));

  function onTriggerKeyDown(event: KeyboardEvent<HTMLButtonElement>) {
    if (event.key === 'Enter' || event.key === ' ' || event.key === 'ArrowDown' || event.key === 'ArrowUp') {
      event.preventDefault();
      setOpen(true);
    }
  }

  const selectedText = selected
    ? selected.triggerLabel ?? (typeof selected.label === 'string' ? selected.label : selected.value)
    : null;

  return (
    <div ref={rootRef} className={`select-menu ${open ? 'open' : ''} ${className}`.trim()}>
      <button
        ref={triggerRef}
        type="button"
        className={`select-trigger${selected ? '' : ' placeholder'}`}
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        disabled={disabled}
        onClick={() =>
          setOpen((current) => {
            if (!current) setKeyword('');
            return !current;
          })
        }
        onKeyDown={onTriggerKeyDown}
      >
        <span className="select-trigger-value">{selectedText ?? placeholder}</span>
        <Icon name="chevron-down" size={16} className="select-caret" />
      </button>
      {open && panelPos !== null
        ? createPortal(
            <div
              ref={panelRef}
              className="select-panel select-panel-portal"
              style={{
                left: panelPos.left,
                top: panelPos.top,
                minWidth: panelPos.minWidth,
                maxHeight: panelPos.maxHeight,
              }}
            >
              {searchable ? (
                <div className="select-search">
                  <Icon name="search" size={15} />
                  <input
                    value={keyword}
                    onChange={(event) => setKeyword(event.target.value)}
                    placeholder={searchPlaceholder}
                    aria-label={searchPlaceholder}
                    autoFocus
                  />
                </div>
              ) : null}
              <div className="select-options" role="listbox" aria-label={ariaLabel}>
                {visibleOptions.length === 0 ? (
                  <div className="select-empty">{emptyText}</div>
                ) : (
                  visibleOptions.map((option) => (
                    <button
                      key={option.value}
                      type="button"
                      role="option"
                      aria-selected={option.value === value}
                      className={`select-option${option.value === value ? ' selected' : ''}`}
                      disabled={option.disabled}
                      onClick={() => choose(option)}
                    >
                      <span className="select-option-label">{option.label}</span>
                      <span className="select-option-tail">
                        {option.note !== undefined ? <span className="select-option-note">{option.note}</span> : null}
                        {option.value === value ? <Icon name="check" size={14} className="select-option-check" /> : null}
                      </span>
                    </button>
                  ))
                )}
              </div>
            </div>,
            document.body,
          )
        : null}
    </div>
  );
}

export function Loading({ label = '加载中…' }: { label?: string }) {
  return <div className="loading" role="status" aria-live="polite">{label}</div>;
}

/** 手写模态对话框（二段确认 / 表单编辑）。支持 Escape，忙碌时禁止误关。 */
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
  const titleId = useId();

  useEffect(() => {
    if (dismissDisabled) return undefined;
    const onKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key === 'Escape') onDismiss();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [dismissDisabled, onDismiss]);

  return (
    <div
      className="dialog-overlay"
      role="presentation"
      onClick={(e) => {
        if (!dismissDisabled && e.target === e.currentTarget) onDismiss();
      }}
    >
      <div className={`dialog${wide ? ' dialog-wide' : ''}`} role="dialog" aria-modal="true" aria-labelledby={titleId} aria-busy={dismissDisabled}>
        <div className="dialog-header">
          <h3 id={titleId}>{title}</h3>
          <button type="button" className="btn btn-ghost btn-icon-only" onClick={onDismiss} disabled={dismissDisabled} title="关闭" aria-label="关闭">
            <Icon name="x" size={17} />
          </button>
        </div>
        <div className="dialog-body">{children}</div>
      </div>
    </div>
  );
}

/** 键值只读展示（详情字段）。 */
export function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="field">
      <div className="field-label">{label}</div>
      <div className="field-value">{children}</div>
    </div>
  );
}

export function EmptyState({ children }: { children: ReactNode }) {
  return <div className="empty-state">{children}</div>;
}

export type IconName =
  | 'alert'
  | 'arrow-left'
  | 'arrow-right'
  | 'check'
  | 'chevron-down'
  | 'download'
  | 'edit'
  | 'filter'
  | 'log-out'
  | 'network'
  | 'plus'
  | 'power'
  | 'refresh'
  | 'search'
  | 'server'
  | 'trash'
  | 'x';

const ICON_PATHS: Record<IconName, string[]> = {
  alert: ['M12 3 2.8 20h18.4L12 3Z', 'M12 9v4', 'M12 17h.01'],
  'arrow-left': ['M19 12H5', 'm12 19-7-7 7-7'],
  'arrow-right': ['M5 12h14', 'm12 5 7 7-7 7'],
  check: ['m5 12 4 4L19 6'],
  'chevron-down': ['m6 9 6 6 6-6'],
  download: ['M12 3v12', 'm7 10 5 5 5-5', 'M5 21h14'],
  edit: ['M12 20h9', 'M16.5 3.5a2.1 2.1 0 0 1 3 3L8 18l-4 1 1-4Z'],
  filter: ['M4 5h16', 'M7 12h10', 'M10 19h4'],
  'log-out': ['M10 17l5-5-5-5', 'M15 12H3', 'M21 3v18'],
  network: ['M4 6h5v5H4z', 'M15 6h5v5h-5z', 'M9.5 8.5h5', 'M12 11v5', 'M4 16h5v5H4z', 'M15 16h5v5h-5z', 'M9 18.5h6'],
  plus: ['M12 5v14', 'M5 12h14'],
  power: ['M12 3v9', 'M18.4 6.6a8 8 0 1 1-12.8 0'],
  refresh: ['M20 11a8 8 0 0 0-14.7-3.9L4 9', 'M4 4v5h5', 'M4 13a8 8 0 0 0 14.7 3.9L20 15', 'M20 20v-5h-5'],
  search: ['M19 11a8 8 0 1 1-16 0 8 8 0 0 1 16 0Z', 'm21 21-4.3-4.3'],
  server: ['M4 4h16v6H4z', 'M4 14h16v6H4z', 'M8 7h.01', 'M8 17h.01'],
  trash: ['M4 7h16', 'M10 11v6', 'M14 11v6', 'M6 7l1 14h10l1-14', 'M9 7V4h6v3'],
  x: ['M6 6l12 12', 'M18 6 6 18'],
};

export function Icon({ name, size = 16, className }: { name: IconName; size?: number; className?: string }) {
  return (
    <svg
      className={className ? `icon ${className}` : 'icon'}
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.8"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      {ICON_PATHS[name].map((path, index) => <path key={`${name}-${index}`} d={path} />)}
    </svg>
  );
}
