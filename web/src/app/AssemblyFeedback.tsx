import { createContext, use, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { type QueryClient, useQuery } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { ApiError, authedFetch, readJson, type AuthenticatedRequest, type Schemas } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { CopyButton } from '@/components/Button';
import { Icon } from '@/components/Icon';
import { getContainerOmpConfigStatus } from '@/features/agent-config/omp/api';
import { getCatalogActivationStatus } from '@/features/agent-config/codex/api';
import { assemblyReloadSummary } from '@/features/resources/AssemblyReload';

const labels = {
  skills: 'Skill 模板',
  instructions: '用户指令',
  mcp: 'MCP',
  plugins: 'Plugin',
  catalog: 'Codex 模型目录',
  omp: 'OMP 配置',
};
export type AssemblyKind = keyof typeof labels;
type Ticket = { kind: AssemblyKind; workerId: string; workerName?: string; operationId: string; label?: string };
type Scope = NonNullable<AuthenticatedRequest['scope']>;
type Tracked = Omit<Ticket, 'workerName'> & { workerName: string; scope: Scope; startedAt: number };
export type AssemblyOutcome = {
  status: 'succeeded' | 'failed' | 'partial' | 'unknown';
  reason?: string;
  operation?: Schemas['InjectionOperation'];
  nativeStatus?: Schemas['CatalogActivationStatus'] | Schemas['OMPApplyStatus'];
};
export type ReportInput = {
  kind: AssemblyKind;
  workerId: string;
  workerName?: string;
  operationId: string;
  label?: string;
  outcome: AssemblyOutcome;
  onReread?: () => void;
};
type Result = { status: 'pending' } | AssemblyOutcome;
type Entry = Tracked & {
  label?: string;
  managedByCaller?: boolean;
  outcome?: AssemblyOutcome;
  toastDismissed?: boolean;
};

const SCOPES: readonly Scope[] = ['owned', 'management'];
const MAX_ENTRIES = 15;
const MAX_VISIBLE_TOASTS = 3;
const STORAGE_PREFIX = 'ap-activity:';
const MAX_STORAGE_AGE_MS = 30 * 60 * 1000;

function entryKey(scope: Scope, operationId: string) {
  return `${scope}:${operationId}`;
}

function storageBaseKey(storageKey: string | undefined): string | undefined {
  if (!storageKey) return undefined;
  return storageKey.replace(/:(owned|management)$/, '');
}

function scopedStorageKey(baseKey: string | undefined, scope: Scope): string | undefined {
  return baseKey ? `${baseKey}:${scope}` : undefined;
}

function capScope(items: Entry[], targetScope: Scope): Entry[] {
  const count = items.reduce((total, item) => total + (item.scope === targetScope ? 1 : 0), 0);
  if (count <= MAX_ENTRIES) return items;
  const dropCount = count - MAX_ENTRIES;
  let dropped = 0;
  return items.filter((item) => {
    if (item.scope === targetScope && dropped < dropCount) {
      dropped += 1;
      return false;
    }
    return true;
  });
}

export function clearStoredActivity() {
  try {
    const keys: string[] = [];
    for (let i = 0; i < window.sessionStorage.length; i += 1) {
      const k = window.sessionStorage.key(i);
      if (k && k.startsWith(STORAGE_PREFIX)) keys.push(k);
    }
    for (const k of keys) window.sessionStorage.removeItem(k);
  } catch {
    // Ignore storage unavailability (e.g. restricted private mode)
  }
}

function loadStoredScopeEntries(storageKey: string | undefined, expectedScope: Scope): Entry[] {
  if (!storageKey) return [];
  try {
    const raw = window.sessionStorage.getItem(storageKey);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    const cutoff = Date.now() - MAX_STORAGE_AGE_MS;
    return parsed
      .filter(
        (item): item is Entry =>
          Boolean(
            item &&
              typeof item.operationId === 'string' &&
              item.operationId.trim().length > 0 &&
              typeof item.startedAt === 'number' &&
              item.startedAt >= cutoff,
          ),
      )
      .filter((item) => Boolean(item.outcome) || (!item.managedByCaller && !item.operationId.startsWith('local-')))
      .slice(-MAX_ENTRIES)
      .map((item) => {
        const { onReread: _ignored, ...rest } = item as Entry & { onReread?: unknown };
        return {
          ...rest,
          scope: expectedScope,
          toastDismissed: Boolean(item.outcome) ? true : Boolean(item.toastDismissed),
        };
      });
  } catch {
    return [];
  }
}

function loadAllStoredEntries(baseKey: string | undefined): Entry[] {
  if (!baseKey) return [];
  return SCOPES.flatMap((s) => loadStoredScopeEntries(scopedStorageKey(baseKey, s), s));
}

function saveStoredEntries(storageKey: string | undefined, entries: Entry[]) {
  if (!storageKey) return;
  try {
    if (entries.length === 0) {
      window.sessionStorage.removeItem(storageKey);
      return;
    }
    window.sessionStorage.setItem(storageKey, JSON.stringify(entries));
  } catch {
    // Ignore quota or storage unavailability
  }
}

const statusTextMap: Record<AssemblyOutcome['status'], string> = {
  succeeded: '操作完成',
  failed: '应用失败',
  partial: '部分结果待核实',
  unknown: '结果无法确认',
};

const statusBadgeMap: Record<AssemblyOutcome['status'], string> = {
  succeeded: 'badge-ok',
  failed: 'badge-error',
  partial: 'badge-warn',
  unknown: 'badge-warn',
};

type AssemblyFeedbackContextValue = {
  scope: Scope;
  track: (ticket: Ticket) => void;
  report: (item: ReportInput) => void;
  pending: (workerId: string, kind?: AssemblyKind) => boolean;
};

const Feedback = createContext<AssemblyFeedbackContextValue | null>(null);

export function useAssemblyFeedback() {
  const value = use(Feedback);
  if (!value) throw new Error('Assembly feedback requires the signed-in shell');
  return value;
}

export function useOptionalAssemblyFeedback() {
  return use(Feedback);
}

function environmentLink(item: Entry) {
  const tab = item.kind === 'catalog' || item.kind === 'omp' ? 'agents' : 'resources';
  const search = new URLSearchParams({ tab });
  if (item.scope === 'management') search.set('scope', 'management');
  return `/environments/${encodeURIComponent(item.workerId)}?${search}`;
}

function entryTitle(item: Entry) {
  return `${item.workerName} · ${item.label ?? labels[item.kind]}`;
}

export function AssemblyFeedback({
  scope,
  pageClient,
  storageKey,
  children,
}: {
  scope: Scope;
  pageClient: QueryClient;
  storageKey?: string;
  children: ReactNode;
}) {
  const baseKey = storageBaseKey(storageKey);
  const [entries, setEntries] = useState<Entry[]>(() => loadAllStoredEntries(baseKey));
  const [panelOpen, setPanelOpen] = useState(false);
  const dockRef = useRef<HTMLDivElement>(null);
  const rereadCallbacksRef = useRef<Map<string, () => void>>(new Map());

  const scopedEntries = useMemo(() => entries.filter((item) => item.scope === scope), [entries, scope]);

  useEffect(() => {
    if (!baseKey) return;
    for (const s of SCOPES) {
      saveStoredEntries(
        scopedStorageKey(baseKey, s),
        entries.filter((entry) => entry.scope === s),
      );
    }
  }, [baseKey, entries]);

  useEffect(() => {
    if (scopedEntries.length === 0 && panelOpen) {
      setPanelOpen(false);
    }
  }, [panelOpen, scopedEntries.length]);

  useEffect(() => {
    const activeKeys = new Set(entries.map((entry) => entryKey(entry.scope, entry.operationId)));
    for (const key of rereadCallbacksRef.current.keys()) {
      if (!activeKeys.has(key)) {
        rereadCallbacksRef.current.delete(key);
      }
    }
  }, [entries]);

  const dismissEntry = useCallback(
    (operationId: string) => {
      rereadCallbacksRef.current.delete(entryKey(scope, operationId));
      setEntries((items) => items.filter((entry) => !(entry.scope === scope && entry.operationId === operationId)));
    },
    [scope],
  );

  const dismissToast = useCallback(
    (operationId: string) => {
      setEntries((items) =>
        items.map((entry) =>
          entry.scope === scope && entry.operationId === operationId ? { ...entry, toastDismissed: true } : entry,
        ),
      );
    },
    [scope],
  );

  const clearFinished = useCallback(() => {
    setEntries((items) => items.filter((entry) => entry.scope !== scope || !entry.outcome));
  }, [scope]);

  const reread = useCallback(
    (operationId: string) => {
      const key = entryKey(scope, operationId);
      const customReread = rereadCallbacksRef.current.get(key);
      const hasCallback = Boolean(customReread);
      setEntries((items) =>
        items.map((entry) => {
          if (entry.scope !== scope || entry.operationId !== operationId) return entry;
          if (entry.managedByCaller && !hasCallback) return entry;
          return { ...entry, outcome: undefined, toastDismissed: false, startedAt: Date.now() };
        }),
      );
      if (customReread) customReread();
    },
    [scope],
  );

  const finish = useCallback(
    (ticket: Tracked, outcome: AssemblyOutcome) => {
      setEntries((items) =>
        items.map((item) => (item === ticket ? { ...item, outcome, toastDismissed: false } : item)),
      );
      if (scope !== ticket.scope) return;
      const { kind, workerId } = ticket;
      if (kind === 'skills') {
        void pageClient.invalidateQueries({ queryKey: queryKeys.resources.workerSkills(workerId) });
      } else if (kind === 'instructions') {
        void pageClient.invalidateQueries({ queryKey: queryKeys.resources.workerInstructions(workerId) });
      } else if (kind === 'mcp') {
        void pageClient.invalidateQueries({ queryKey: queryKeys.resources.workerMcp(workerId) });
        void pageClient.invalidateQueries({ queryKey: queryKeys.resources.workerMcpNative(workerId) });
      } else if (kind === 'catalog' || kind === 'omp') {
        void pageClient.invalidateQueries({
          queryKey:
            kind === 'catalog'
              ? queryKeys.agentConfig.catalogActivation(workerId)
              : queryKeys.agentConfig.ompApply(workerId),
          refetchType: 'none',
        });
        if (outcome.nativeStatus) {
          pageClient.setQueryData(
            kind === 'catalog'
              ? queryKeys.agentConfig.catalogActivation(workerId, ticket.operationId)
              : queryKeys.agentConfig.ompApply(workerId, ticket.operationId),
            outcome.nativeStatus,
          );
        }
        void pageClient.invalidateQueries({ queryKey: queryKeys.environments.detail(workerId) });
      }
    },
    [pageClient, scope],
  );

  const track = useCallback(
    (ticket: Ticket) => {
      const opId = ticket.operationId.trim();
      if (!opId) return;
      const entry: Entry = {
        ...ticket,
        workerName: ticket.workerName || ticket.workerId,
        operationId: opId,
        scope,
        startedAt: Date.now(),
        toastDismissed: false,
      };
      setEntries((items) => {
        const filtered = items.filter((item) => !(item.scope === scope && item.operationId === opId));
        return capScope([...filtered, entry], scope);
      });
    },
    [scope],
  );

  const report = useCallback(
    (input: ReportInput) => {
      const opId =
        input.operationId.trim() || `local-${input.kind}-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`;
      const key = entryKey(scope, opId);
      if (input.onReread) {
        rereadCallbacksRef.current.set(key, input.onReread);
      } else {
        rereadCallbacksRef.current.delete(key);
      }
      const nextEntry: Entry = {
        kind: input.kind,
        workerId: input.workerId,
        workerName: input.workerName || input.workerId,
        operationId: opId,
        label: input.label,
        scope,
        startedAt: Date.now(),
        managedByCaller: true,
        outcome: input.outcome,
        toastDismissed: false,
      };
      setEntries((items) => {
        const existingIndex = items.findIndex((item) => item.scope === scope && item.operationId === opId);
        if (existingIndex >= 0) {
          const copy = [...items];
          copy[existingIndex] = { ...copy[existingIndex]!, ...nextEntry };
          return copy;
        }
        return capScope([...items, nextEntry], scope);
      });
    },
    [scope],
  );

  const pending = useCallback(
    (id: string, kind?: AssemblyKind) =>
      entries.some(
        (item) => !item.outcome && item.scope === scope && item.workerId === id && (!kind || item.kind === kind),
      ),
    [entries, scope],
  );

  const contextValue = useMemo<AssemblyFeedbackContextValue>(
    () => ({ scope, track, report, pending }),
    [scope, track, report, pending],
  );

  // Close Activity Panel on Escape or outside click
  useEffect(() => {
    if (!panelOpen) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setPanelOpen(false);
    };
    const onPointerDown = (event: PointerEvent) => {
      if (dockRef.current && !dockRef.current.contains(event.target as Node)) {
        setPanelOpen(false);
      }
    };
    document.addEventListener('keydown', onKeyDown);
    document.addEventListener('pointerdown', onPointerDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
      document.removeEventListener('pointerdown', onPointerDown);
    };
  }, [panelOpen]);

  const activeCount = scopedEntries.filter((item) => !item.outcome).length;
  const errorCount = scopedEntries.filter((item) => item.outcome?.status === 'failed').length;
  const warnCount = scopedEntries.filter(
    (item) => item.outcome?.status === 'unknown' || item.outcome?.status === 'partial',
  ).length;
  const finishedCount = scopedEntries.length - activeCount;

  const dockTone =
    activeCount > 0 ? 'running' : errorCount > 0 ? 'error' : warnCount > 0 ? 'warn' : 'ok';
  const dockSummary =
    activeCount > 0
      ? `处理中 ${activeCount}`
      : errorCount > 0
        ? `失败 ${errorCount}${scopedEntries.length > errorCount ? ` / ${scopedEntries.length}` : ''}`
        : warnCount > 0
          ? `待确认 ${warnCount}${scopedEntries.length > warnCount ? ` / ${scopedEntries.length}` : ''}`
          : `已完成 ${scopedEntries.length}`;

  const allVisibleToasts = panelOpen ? [] : scopedEntries.filter((item) => !item.toastDismissed);
  const visibleToasts = allVisibleToasts.slice(-MAX_VISIBLE_TOASTS);

  return (
    <Feedback value={contextValue}>
      {/* Background watchers stay mounted across both scopes for poll-tracked entries */}
      {entries.map((item) =>
        !item.outcome && !item.managedByCaller && item.operationId && !item.operationId.startsWith('local-') ? (
          <Watch key={entryKey(item.scope, item.operationId)} ticket={item} onFinish={finish} />
        ) : null,
      )}

      {children}

      {scopedEntries.length > 0 ? (
        <div ref={dockRef} className="assembly-notices" aria-label="装配操作通知">
          {/* Layer 1: Minimalist Floating Toasts (stacked up to 3, hidden while Activity Panel is open) */}
          {visibleToasts.length > 0 ? (
            <div className="assembly-toast-stack">
              {visibleToasts.map((item) => (
                <AssemblyToast
                  key={entryKey(item.scope, item.operationId)}
                  item={item}
                  canReread={!item.managedByCaller || rereadCallbacksRef.current.has(entryKey(item.scope, item.operationId))}
                  onOpenDetails={() => setPanelOpen(true)}
                  onReread={() => reread(item.operationId)}
                  onDismissToast={dismissToast}
                />
              ))}
            </div>
          ) : null}

          {/* Layer 2: Activity Center Popover Panel */}
          {panelOpen ? (
            <section className="activity-panel" aria-label="装配活动中心">
              <header className="activity-panel-head">
                <div className="row" style={{ gap: 8 }}>
                  <strong>装配活动</strong>
                  <span className="activity-count">{scopedEntries.length}</span>
                </div>
                <div className="row" style={{ gap: 4 }}>
                  {finishedCount > 0 ? (
                    <button type="button" className="btn btn-ghost btn-small" onClick={clearFinished}>
                      清空已结束
                    </button>
                  ) : null}
                  <button
                    type="button"
                    className="btn btn-ghost btn-icon-only btn-small"
                    aria-label="关闭活动面板"
                    onClick={() => setPanelOpen(false)}
                  >
                    <Icon name="x" size={14} />
                  </button>
                </div>
              </header>

              <div className="activity-panel-body">
                {[...scopedEntries].reverse().map((item) => {
                  const title = entryTitle(item);
                  const outcome = item.outcome;
                  const envHref = environmentLink(item);
                  const operation = outcome?.operation;
                  const showOpId = Boolean(item.operationId) && !item.operationId.startsWith('local-');
                  return (
                    <article className="activity-item" key={entryKey(item.scope, item.operationId)}>
                      <div className="activity-item-head">
                        <div className="activity-item-title">
                          {!outcome ? (
                            <Icon name="spinner" size={15} className="spin activity-icon-info" />
                          ) : outcome.status === 'succeeded' ? (
                            <Icon name="check-circle" size={15} className="activity-icon-ok" />
                          ) : (
                            <Icon
                              name="alert"
                              size={15}
                              className={outcome.status === 'failed' ? 'activity-icon-error' : 'activity-icon-warn'}
                            />
                          )}
                          <span className="activity-item-name" title={title}>
                            <strong>{item.workerName}</strong>
                            <span className="muted"> · {item.label ?? labels[item.kind]}</span>
                          </span>
                        </div>
                        <div className="row" style={{ gap: 6, flexShrink: 0 }}>
                          <span className={`badge ${outcome ? statusBadgeMap[outcome.status] : 'badge-info'}`}>
                            <span className="badge-dot" aria-hidden="true" />
                            {outcome ? statusTextMap[outcome.status] : '处理中'}
                          </span>
                          <button
                            type="button"
                            className="btn btn-ghost btn-icon-only btn-xs"
                            aria-label={`关闭通知：${title}`}
                            onClick={() => dismissEntry(item.operationId)}
                          >
                            <Icon name="x" size={12} />
                          </button>
                        </div>
                      </div>

                      {outcome && (outcome.reason || operation) ? (
                        <div className="activity-item-details">
                          {outcome.reason ? <p className="activity-item-reason">{outcome.reason}</p> : null}
                          {operation ? (
                            operation.items?.length ? (
                              <ul className="activity-dir-list">
                                {operation.items.map((file) => (
                                  <li key={file.directory} className="activity-dir-row">
                                    <code className="mono">{file.directory}</code>
                                    <span
                                      className={`activity-dir-state ${
                                        file.status === 'succeeded'
                                          ? 'is-ok'
                                          : file.status === 'failed'
                                            ? 'is-error'
                                            : 'is-warn'
                                      }`}
                                    >
                                      {file.status === 'succeeded'
                                        ? '目录已写入'
                                        : file.status === 'failed'
                                          ? '写入失败'
                                          : '结果未知'}
                                    </span>
                                  </li>
                                ))}
                              </ul>
                            ) : !outcome.reason ? (
                              <p className="activity-item-reason">
                                {outcome.status === 'succeeded'
                                  ? '配置已同步完成。'
                                  : item.kind === 'skills'
                                    ? '目录写入结果未知。'
                                    : outcome.status === 'failed'
                                      ? '操作执行失败。'
                                      : '操作结果待核实。'}
                              </p>
                            ) : null
                          ) : null}
                          {operation?.reload && outcome.status !== 'failed' ? (() => {
                            const reloadText = assemblyReloadSummary(operation.reloadStatus);
                            return reloadText !== outcome.reason ? (
                              <p className="activity-item-reason">{reloadText}</p>
                            ) : null;
                          })() : null}
                        </div>
                      ) : null}

                      <footer className="activity-item-foot">
                        {showOpId ? (
                          <span className="activity-op-id">
                            <span className="mono" title={item.operationId}>
                              {item.operationId.length > 14 ? `${item.operationId.slice(0, 14)}…` : item.operationId}
                            </span>
                            <CopyButton value={item.operationId} label="复制操作 ID" />
                          </span>
                        ) : (
                          <span />
                        )}
                        <div className="row" style={{ gap: 4 }}>
                          {outcome?.status === 'unknown' &&
                          (!item.managedByCaller || rereadCallbacksRef.current.has(entryKey(item.scope, item.operationId))) ? (
                            <button
                              type="button"
                              className="btn btn-ghost btn-small"
                              onClick={() => reread(item.operationId)}
                            >
                              回读操作状态
                            </button>
                          ) : null}
                          <Link
                            className="btn btn-ghost btn-small"
                            to={envHref}
                            onClick={() => setPanelOpen(false)}
                          >
                            查看环境
                          </Link>
                        </div>
                      </footer>
                    </article>
                  );
                })}
              </div>
            </section>
          ) : null}

          {/* Activity Center Corner Trigger Badge */}
          <button
            type="button"
            className={`activity-trigger is-${dockTone}${panelOpen ? ' is-open' : ''}`}
            aria-expanded={panelOpen}
            aria-label="打开装配活动中心"
            onClick={() => setPanelOpen((open) => !open)}
          >
            <span className={`activity-dot is-${dockTone}`} aria-hidden="true" />
            <Icon name="bell" size={14} />
            <span className="activity-trigger-label">{dockSummary}</span>
            <Icon name="chevron-down" size={12} className="activity-trigger-caret" />
          </button>
        </div>
      ) : null}
    </Feedback>
  );
}

function AssemblyToast({
  item,
  canReread,
  onOpenDetails,
  onReread,
  onDismissToast,
}: {
  item: Entry;
  canReread: boolean;
  onOpenDetails: () => void;
  onReread: () => void;
  onDismissToast: (operationId: string) => void;
}) {
  const { outcome } = item;
  const title = entryTitle(item);
  const success = outcome?.status === 'succeeded';
  const envHref = environmentLink(item);

  // Auto-hide the floating toast on success after 3.5s while keeping the record in Activity Center
  useEffect(() => {
    if (!success) return;
    const timer = window.setTimeout(() => onDismissToast(item.operationId), 3500);
    return () => window.clearTimeout(timer);
  }, [item.operationId, onDismissToast, success]);

  if (!outcome) {
    return (
      <div className="assembly-toast is-running" role="status">
        <Icon name="spinner" size={15} className="spin activity-icon-info" />
        <div className="assembly-toast-body">
          <div className="assembly-toast-title">{title}：处理中</div>
        </div>
        <button
          type="button"
          className="btn btn-ghost btn-icon-only btn-xs"
          aria-label={`收起提示：${title}`}
          onClick={() => onDismissToast(item.operationId)}
        >
          <Icon name="x" size={12} />
        </button>
      </div>
    );
  }

  const toneClass = success ? 'is-ok' : outcome.status === 'failed' ? 'is-error' : 'is-warn';
  const message = statusTextMap[outcome.status];

  return (
    <div className={`assembly-toast ${toneClass}`} role={success ? 'status' : 'alert'}>
      <Icon
        name={success ? 'check-circle' : 'alert'}
        size={15}
        className={success ? 'activity-icon-ok' : outcome.status === 'failed' ? 'activity-icon-error' : 'activity-icon-warn'}
      />
      <div className="assembly-toast-body">
        <div className="assembly-toast-title">
          <strong>{title}</strong>：{message}
        </div>
        {outcome.reason ? (
          <div className="assembly-toast-reason" title={outcome.reason}>
            {outcome.reason}
          </div>
        ) : null}
        <div className="assembly-toast-actions">
          <button type="button" className="assembly-toast-action" onClick={onOpenDetails}>
            查看详情
          </button>
          {outcome.status === 'unknown' && canReread ? (
            <button type="button" className="assembly-toast-action" onClick={onReread}>
              回读状态
            </button>
          ) : null}
          {!success ? (
            <Link className="assembly-toast-action" to={envHref}>
              查看环境
            </Link>
          ) : null}
        </div>
      </div>
      <button
        type="button"
        className="btn btn-ghost btn-icon-only btn-xs"
        aria-label={`关闭通知：${title}`}
        onClick={() => onDismissToast(item.operationId)}
      >
        <Icon name="x" size={12} />
      </button>
    </div>
  );
}

function Watch({ ticket, onFinish }: { ticket: Tracked; onFinish: (ticket: Tracked, outcome: AssemblyOutcome) => void }) {
  const result = useQuery({
    queryKey: ['assembly-feedback', ticket.scope, ticket.workerId, ticket.kind, ticket.operationId, ticket.startedAt],
    queryFn: ({ signal }) => readStatus(ticket, AbortSignal.any([signal, AbortSignal.timeout(10_000)])),
    retry: (count, error) => count === 0 && (!(error instanceof ApiError) || error.status >= 500),
    gcTime: 0,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    refetchIntervalInBackground: true,
    refetchInterval: ({ state }) =>
      state.data?.status === 'pending'
        ? ticket.kind === 'skills' || ticket.kind === 'instructions' || ticket.kind === 'mcp'
          ? 1000
          : 2000
        : false,
  });
  useEffect(() => {
    if (result.isError) {
      onFinish(ticket, {
        status: 'unknown',
        reason: result.error instanceof ApiError && result.error.status === 404 ? '未找到本次操作的结果。' : '状态查询失败。',
      });
    } else if (result.data && result.data.status !== 'pending') {
      onFinish(ticket, result.data);
    }
  }, [onFinish, result.data, result.error, result.isError, ticket]);
  return null;
}

async function readStatus(ticket: Tracked, signal: AbortSignal): Promise<Result> {
  if (Date.now() - ticket.startedAt >= 300_000) return { status: 'unknown', reason: '等待结果超时。' };
  const { kind, workerId, operationId, scope } = ticket;
  const init = { scope, signal };
  if (kind === 'skills') {
    const { operation } = await readJson<Schemas['WorkerSkills']>(
      await authedFetch(`/v1/containers/${encodeURIComponent(workerId)}/skills`, init),
    );
    if (operation?.id !== operationId) return { status: 'unknown', reason: '未找到本次操作的结果。' };
    if (operation.status === 'accepted' || operation.status === 'dispatched') return { status: 'pending' };
    return { status: operation.status === 'completed' ? 'succeeded' : operation.status, operation };
  }
  if (kind === 'instructions') {
    const { items } = await readJson<{ items?: Schemas['InjectionOperation'][] }>(
      await authedFetch(`/v1/containers/${encodeURIComponent(workerId)}/instructions`, init),
    );
    const operation = items?.find((item) => item.id === operationId);
    if (!operation) return { status: 'unknown', reason: '未找到本次操作的结果。' };
    if (operation.status === 'accepted' || operation.status === 'dispatched') return { status: 'pending' };
    const status: AssemblyOutcome['status'] =
      operation.status === 'completed'
        ? 'succeeded'
        : operation.status === 'partial'
          ? 'partial'
          : operation.status === 'failed'
            ? 'failed'
            : !operation.status
              ? operation.file === 'succeeded'
                ? 'succeeded'
                : operation.file === 'failed'
                  ? 'failed'
                  : 'unknown'
              : 'unknown';
    return { status, reason: operation.reason, operation };
  }
  if (kind === 'mcp') {
    const { operation } = await readJson<{ operation?: Schemas['MCPOperation'] }>(
      await authedFetch(`/v1/containers/${encodeURIComponent(workerId)}/mcp`, init),
    );
    if (!operation || operation.id !== operationId) return { status: 'unknown', reason: '未找到本次操作的结果。' };
    if (operation.status === 'accepted' || operation.status === 'dispatched') return { status: 'pending' };
    const status =
      operation.status === 'completed' ? 'succeeded' : operation.status === 'partial' ? 'partial' : 'unknown';
    const reason =
      operation.status === 'completed'
        ? 'MCP 工具配置已同步并生效。'
        : operation.status === 'partial'
          ? '部分 Agent 或连接未就绪，请进入环境查看详情。'
          : '结果尚未确认，请点击回读状态核实。';
    return { status, reason };
  }
  if (kind !== 'catalog' && kind !== 'omp') {
    throw new Error(`Unsupported tracked assembly kind: ${kind}`);
  }
  const state =
    kind === 'catalog'
      ? await getCatalogActivationStatus(workerId, operationId, init)
      : await getContainerOmpConfigStatus(workerId, operationId, init);
  if (state.operationId !== operationId || state.status === 'none') return { status: 'unknown', reason: '未找到本次操作的结果。' };
  if (state.status === 'activating' || state.status === 'applying') return { status: 'pending' };
  if (state.status === 'activated') return { status: 'succeeded', nativeStatus: state };
  const { result } = state;
  const stageReason =
    result &&
    (result.file.reason ||
      result.discovery.reason ||
      result.directories.find((item) => item.reason)?.reason ||
      result.sessions.find((item) => item.reason)?.reason);
  return { status: state.status, reason: state.failedReason || stageReason, nativeStatus: state };
}
