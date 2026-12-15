import { useEffect, useRef, useState } from 'react';
import { useQueries, useQuery, useQueryClient, type UseQueryResult } from '@tanstack/react-query';
import { ApiError } from '@/api/client';
import { injectionTargets } from '@/api/containers';
import { useOptionalAssemblyFeedback, type AssemblyOutcome } from '@/app/AssemblyFeedback';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { ToggleSwitch } from '@/components/Switch';
import { Icon } from '@/components/Icon';
import { EmptyState, Field, Loading } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { applyNativePlugin, installLibraryPlugin, listNativePlugins, listPluginSources } from './api';
import type {
  Agent,
  NativeHookReview,
  NativePluginInventory,
  NativePluginRequest,
  NativePluginResult,
  PluginEntry,
  PluginSource,
} from './api';

export const AGENT_LABELS: Record<Agent, string> = { codex: 'Codex', omp: 'OMP' };

export const RESULT_LABELS = {
  completed: '已完成',
  partial: '原生操作完成 · 持久化未知',
  unknown: '结果未知',
  failed: '失败',
};

export type HookChange = {
  agent: Agent;
  request: NativePluginRequest & { action: 'trust' | 'untrust' | 'enable' | 'disable' };
};

export type HookGroup = {
  agent: Agent;
  pluginId: string;
  name: string;
  hooks: NativePluginInventory['hooks'];
};

export function uncertainPluginResult(error: unknown): NativePluginResult {
  const rejected = error instanceof ApiError && error.status >= 400 && error.status < 500 && error.status !== 408;
  return {
    status: rejected ? 'failed' : 'unknown',
    native: rejected ? 'failed' : 'unknown',
    persistence: 'unknown',
    reason: rejected ? error.message : '请求结果未确认',
    effect: 'new-session',
  };
}

export function pluginOutcome(value: NativePluginResult, fallbackSuccess?: string): AssemblyOutcome {
  if (value.status === 'completed') {
    return { status: 'succeeded', reason: value.reason || fallbackSuccess };
  }
  if (value.status === 'failed') {
    return { status: 'failed', reason: value.reason || '操作失败。' };
  }
  if (value.status === 'partial') {
    return { status: 'partial', reason: value.reason || RESULT_LABELS.partial };
  }
  return { status: 'unknown', reason: value.reason || '结果未知，请刷新原生状态核实。' };
}

export function PluginResultBanner({ value }: { value: NativePluginResult | null }) {
  if (!value) return null;
  const tone = value.status === 'completed' ? 'badge-ok' : value.status === 'failed' ? 'badge-error' : 'badge-warn';
  const label = RESULT_LABELS[value.status] ?? RESULT_LABELS.unknown;
  return (
    <div role="status" className="card-subtle row">
      <span className={`badge ${tone}`}>
        <span className="badge-dot" aria-hidden="true" />
        {label}
      </span>
      {value.reason ? <span className="muted small">{value.reason}</span> : null}
    </div>
  );
}

export function PluginApplyDialog({
  source,
  plugin,
  worker,
  workerName,
  onClose,
}: {
  source: PluginSource;
  plugin: PluginEntry;
  worker?: string;
  workerName?: string;
  onClose: () => void;
}) {
  const toast = useToast();
  const feedback = useOptionalAssemblyFeedback();
  const environments = useQuery({ ...injectionTargets, enabled: !worker });
  const [selected, setSelected] = useState(worker ?? '');
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<NativePluginResult | null>(null);
  const client = useQueryClient();
  const writing = useRef(false);
  const active = useRef(true);
  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
    };
  }, []);
  const workers = (environments.data ?? []).filter((item) => item.status === 'running' && item.agents?.includes(source.agent));
  const selectedWorker = workers.find((item) => item.id === selected);
  const target = worker ?? selectedWorker?.id;
  const targetName = workerName ?? selectedWorker?.name ?? target;
  const inventoryKey = ['native-plugins', target, source.agent];
  const readback = useQuery({
    queryKey: inventoryKey,
    queryFn: () => listNativePlugins(target!, source.agent),
    enabled: !!target && !!result,
    refetchOnWindowFocus: false,
  });
  const installed = readback.data?.plugins.find((item) => item.id === plugin.id);

  async function apply() {
    if (writing.current || !target || result) return;
    writing.current = true;
    setBusy(true);
    let value: NativePluginResult;
    try {
      value = await installLibraryPlugin(target, source, plugin);
    } catch (error) {
      value = uncertainPluginResult(error);
    }
    void client.invalidateQueries({ queryKey: inventoryKey, exact: true });
    if (feedback) {
      feedback.report({
        kind: 'plugins',
        workerId: target,
        workerName: targetName,
        operationId: `local-plugin-apply-${Date.now()}`,
        label: `应用 Plugin「${plugin.name}」`,
        outcome: pluginOutcome(value, `已安装 ${AGENT_LABELS[source.agent]} 插件「${plugin.name}」，新会话生效。`),
      });
    } else {
      if (value.status === 'completed') toast.success(`已应用 Plugin「${plugin.name}」`);
      else if (value.status === 'failed') toast.error(value.reason || `应用 Plugin「${plugin.name}」失败`);
      else toast.warning(value.reason || 'Plugin 应用结果待确认');
    }
    if (active.current) setResult(value);
    writing.current = false;
    if (active.current) setBusy(false);
  }

  return (
    <Dialog
      title={`应用 Plugin · ${plugin.name}`}
      onDismiss={() => {
        if (!writing.current) onClose();
      }}
      dismissDisabled={busy}
    >
      <div className="stack">
        {worker ? (
          <Field label="目标环境"><span className="mono">{worker}</span></Field>
        ) : (
          <div className="form-field">
            <span className="field-label">目标环境</span>
            <SelectMenu
              ariaLabel="选择目标环境"
              value={selected}
              onChange={setSelected}
              disabled={busy || !!result}
              placeholder="选择环境"
              searchable
              options={workers.map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}` }))}
            />
          </div>
        )}
        {!worker ? (
          <>
            <ErrorBanner error={environments.error} />
            {environments.isPending ? <Loading /> : !workers.length ? <span className="muted small">暂无可用环境</span> : null}
          </>
        ) : null}
        <div className="kv-grid">
          <Field label="Agent">{AGENT_LABELS[source.agent]}</Field>
          <Field label="Plugin"><span className="mono">{plugin.id}</span></Field>
          <Field label="库快照版本">{plugin.version || '—'}</Field>
          {plugin.description ? (
            <div style={{ gridColumn: '1 / -1' }}>
              <Field label="用途">{plugin.description}</Field>
            </div>
          ) : null}
          <div style={{ gridColumn: '1 / -1' }}>
            <Field label="来源"><span className="mono">{source.url}</span></Field>
          </div>
          {plugin.source ? (
            <div style={{ gridColumn: '1 / -1' }}>
              <Field label="原生插件来源">
                <pre className="code-block" style={{ width: '100%' }}>{JSON.stringify(plugin.source, null, 2)}</pre>
              </Field>
            </div>
          ) : null}
          {readback.isFetching ? (
            <Field label="实际安装版本">正在回读…</Field>
          ) : readback.isSuccess ? (
            <>
              <Field label="实际安装版本">{installed?.version || (installed ? '未知' : '未安装')}</Field>
              <Field label="插件状态">{!installed ? '未安装' : installed.enabled === undefined ? '未知' : installed.enabled ? '启用' : '停用'}</Field>
              {installed ? (
                <div style={{ gridColumn: '1 / -1' }}>
                  <Field label="实际来源"><span className="mono">{installed.source}</span></Field>
                </div>
              ) : null}
            </>
          ) : null}
        </div>
        {!feedback ? <PluginResultBanner value={result} /> : null}
        <ErrorBanner error={readback.error} />
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={onClose}>{result ? '关闭' : '取消'}</button>
          {result ? (
            <button type="button" className="btn" disabled={readback.isFetching} onClick={() => void readback.refetch()}>
              刷新原生状态
            </button>
          ) : (
            <button type="button" className="btn btn-primary" disabled={busy || !target} onClick={() => void apply()}>
              {busy ? '应用中…' : '确认应用'}
            </button>
          )}
        </div>
      </div>
    </Dialog>
  );
}

export function PluginPickerDialog({
  agents,
  onSelect,
  onClose,
}: {
  agents: Agent[];
  onSelect: (selection: { source: PluginSource; plugin: PluginEntry }) => void;
  onClose: () => void;
}) {
  const [keyword, setKeyword] = useState('');
  const libraries = useQueries({
    queries: agents.map((agent) => ({
      queryKey: ['plugin-sources', agent],
      queryFn: () => listPluginSources(agent),
    })),
  });

  return (
    <Dialog title="选择 Plugin" onDismiss={onClose}>
      <div className="stack">
        <SearchInput value={keyword} onChange={setKeyword} placeholder="搜索名称或 ID" ariaLabel="搜索库中 Plugin" />
        <ErrorBanner error={libraries.find((query) => query.error)?.error} />
        {libraries.some((query) => query.isPending) ? (
          <Loading />
        ) : (
          <div className="stack-sm">
            {libraries
              .flatMap((query) => query.data?.items ?? [])
              .flatMap((source) =>
                (source.plugins ?? [])
                  .filter((plugin) => `${plugin.name} ${plugin.id}`.toLowerCase().includes(keyword.trim().toLowerCase()))
                  .map((plugin) => (
                    <button
                      type="button"
                      key={`${source.id}:${plugin.id}`}
                      className="selection-card"
                      style={{ alignItems: 'center', justifyContent: 'space-between', width: '100%' }}
                      onClick={() => onSelect({ source, plugin })}
                    >
                      <span className="row" style={{ gap: 10 }}>
                        <span className="skill-icon-badge"><Icon name="package" size={16} /></span>
                        <span className="stack-sm" style={{ gap: 2 }}>
                          <strong>{plugin.name}</strong>
                          <span className="muted small">{AGENT_LABELS[source.agent]} · {source.name}</span>
                        </span>
                      </span>
                      <span className="btn btn-primary btn-small">选择</span>
                    </button>
                  )),
              )}
          </div>
        )}
        {libraries.every((query) => query.isSuccess && !query.data.items.some((source) => source.plugins.length)) ? (
          <EmptyState icon="package" compact>
            <h3>暂无 Plugin</h3>
          </EmptyState>
        ) : null}
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={onClose}>取消</button>
        </div>
      </div>
    </Dialog>
  );
}

export function HookInspectorDialog({
  group,
  locked,
  busy,
  error,
  result,
  onInspect,
  onApply,
  onDismiss,
}: {
  group: HookGroup;
  locked: boolean;
  busy: boolean;
  error: unknown;
  result: NativePluginResult | null;
  onInspect: (agent: Agent, hook: NativePluginInventory['hooks'][number]) => void;
  onApply: (change: HookChange) => void;
  onDismiss: () => void;
}) {
  const [confirmingUntrustKey, setConfirmingUntrustKey] = useState<string | null>(null);
  const events = new Map<string, NativePluginInventory['hooks']>();
  for (const hook of [...group.hooks].sort((a, b) => (a.displayOrder ?? 0) - (b.displayOrder ?? 0))) {
    const handlers = events.get(hook.eventName);
    if (handlers) handlers.push(hook);
    else events.set(hook.eventName, [hook]);
  }

  return (
    <Dialog
      title={`${group.name} · Hook`}
      onDismiss={onDismiss}
      dismissDisabled={busy}
      wide
    >
      <div className="stack">
        <div className="row">
          <span className="chip">{AGENT_LABELS[group.agent]}</span>
          <span className="chip">{group.hooks.length} {group.agent === 'omp' ? '个入口' : '个 Hook'}</span>
          {group.agent === 'omp' ? (
            <span className="badge badge-warn" title="Hook 入口已发现，注册与执行状态未确认">
              <span className="badge-dot" aria-hidden="true" />
              注册 / 执行未知
            </span>
          ) : null}
        </div>
        {[...events].map(([event, handlers]) => (
          <section className="stack-sm" key={event}>
            <div className="section-head">
              <h4>{event === 'entry' ? 'Hook 入口' : event}</h4>
              {handlers.length > 1 ? <span className="chip">{handlers.length}</span> : null}
            </div>
            {handlers.map((hook) => {
              const managed = hook.isManaged || hook.trustStatus === 'managed';
              return (
                <div className="card-subtle stack-sm" key={hook.key}>
                  {group.agent === 'codex' ? (
                    <div className="section-head">
                      <div className="row">
                        <span className={`badge ${managed ? 'badge-neutral' : hook.trustStatus === 'trusted' ? 'badge-ok' : 'badge-warn'}`}>
                          {hook.trustStatus === 'trusted' ? <Icon name="check" size={12} /> : <span className="badge-dot" aria-hidden="true" />}
                          {managed
                            ? '受管理 · 只读'
                            : hook.trustStatus === 'trusted'
                              ? '已信任'
                              : hook.trustStatus === 'modified'
                                ? '内容已变化'
                                : hook.trustStatus === 'untrusted'
                                  ? '待审阅'
                                  : hook.trustStatus}
                        </span>
                        {!managed && ['untrusted', 'modified'].includes(hook.trustStatus) ? (
                          <button type="button" className="btn btn-small" disabled={locked || !hook.currentHash} onClick={() => onInspect(group.agent, hook)}>
                            审阅并信任
                          </button>
                        ) : !managed && hook.trustStatus === 'trusted' ? (
                          confirmingUntrustKey === hook.key ? (
                            <span className="row" style={{ gap: 6 }}>
                              <button
                                type="button"
                                className="btn btn-small"
                                disabled={busy}
                                onClick={() => setConfirmingUntrustKey(null)}
                              >
                                取消
                              </button>
                              <button
                                type="button"
                                className="btn btn-danger btn-small"
                                disabled={locked || !hook.currentHash}
                                onClick={() => {
                                  setConfirmingUntrustKey(null);
                                  onApply({
                                    agent: group.agent,
                                    request: { action: 'untrust', key: hook.key, currentHash: hook.currentHash, confirmed: true },
                                  });
                                }}
                              >
                                确认撤销信任
                              </button>
                            </span>
                          ) : (
                            <button
                              type="button"
                              className="btn btn-danger-ghost btn-small"
                              disabled={locked || !hook.currentHash}
                              onClick={() => setConfirmingUntrustKey(hook.key)}
                            >
                              撤销信任
                            </button>
                          )
                        ) : null}
                      </div>
                      <ToggleSwitch
                        label="启用"
                        checked={hook.enabled === true}
                        disabled={locked || !!managed || hook.trustStatus !== 'trusted' || hook.enabled === undefined || !hook.currentHash}
                        onCheckedChange={(checked) => {
                          onApply({
                            agent: group.agent,
                            request: { action: checked ? 'enable' : 'disable', key: hook.key, currentHash: hook.currentHash, confirmed: true },
                          });
                        }}
                      />
                    </div>
                  ) : null}
                  <pre className="code-block">{hook.command ?? hook.sourcePath}</pre>
                  {hook.command ? (
                    <details className="small muted">
                      <summary>来源</summary>
                      <div style={{ marginTop: 6 }}>
                        <Field label="文件"><span className="mono">{hook.sourcePath}</span></Field>
                      </div>
                    </details>
                  ) : null}
                </div>
              );
            })}
          </section>
        ))}
        <ErrorBanner error={error} />
        <PluginResultBanner value={result} />
      </div>
    </Dialog>
  );
}

export function HookTrustDialog({
  draft,
  review,
  reviewing,
  busy,
  locked,
  error,
  result,
  onConfirm,
  onDismiss,
}: {
  draft: HookChange;
  review: NativeHookReview | null;
  reviewing: boolean;
  busy: boolean;
  locked: boolean;
  error: unknown;
  result: NativePluginResult | null;
  onConfirm: () => void;
  onDismiss: () => void;
}) {
  return (
    <Dialog
      title="审阅并信任 Hook"
      onDismiss={onDismiss}
      dismissDisabled={busy}
      wide
    >
      <div className="stack">
        <div className="row">
          <span className="chip">{AGENT_LABELS[draft.agent]}</span>
          <span className="chip">新会话生效</span>
        </div>
        {reviewing ? (
          <Loading />
        ) : review ? (
          <>
            <div className="kv-grid">
              <Field label="Plugin">{review.pluginId}</Field>
              <Field label="源内容">{review.contentComplete ? '完整' : '不完整'}</Field>
              <div style={{ gridColumn: '1 / -1' }}>
                <Field label="来源"><span className="mono">{review.sourcePath}</span></Field>
              </div>
              <div style={{ gridColumn: '1 / -1' }}>
                <Field label="执行权限">Worker 用户权限 · 非沙箱 · 非平台安全认证</Field>
              </div>
              <div style={{ gridColumn: '1 / -1' }}>
                <Field label="指纹范围">原生 key / currentHash · 不保证覆盖运行时产物</Field>
              </div>
            </div>
            {review.command ? (
              <Field label="命令">
                <pre className="code-block" style={{ width: '100%' }}>{review.command}</pre>
              </Field>
            ) : null}
            {review.files.map((file, index) => (
              <details className="card-subtle" key={`${file.path}:${index}`}>
                <summary className="mono small">{file.path}</summary>
                <pre className="code-block" style={{ marginTop: 'var(--space-2)' }}>{file.content}</pre>
              </details>
            ))}
          </>
        ) : null}
        <ErrorBanner error={error} />
        <PluginResultBanner value={result} />
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={onDismiss}>{result ? '关闭' : '取消'}</button>
          <button
            type="button"
            className="btn btn-primary"
            disabled={locked || !!result || !review}
            onClick={onConfirm}
          >
            {busy ? '处理中…' : '确认信任'}
          </button>
        </div>
      </div>
    </Dialog>
  );
}

type PluginAction = 'plugin-enable' | 'plugin-disable' | 'update' | 'uninstall';
const actionLabels: Record<PluginAction, string> = {
  'plugin-enable': '启用',
  'plugin-disable': '停用',
  update: '更新插件',
  uninstall: '卸载',
};

export function PluginMaintenanceDialog({
  worker,
  workerName,
  agent,
  id,
  inventory,
  onClose,
}: {
  worker: string;
  workerName?: string;
  agent: Agent;
  id: string;
  inventory: UseQueryResult<NativePluginInventory>;
  onClose: () => void;
}) {
  const toast = useToast();
  const feedback = useOptionalAssemblyFeedback();
  const [busyAction, setBusyAction] = useState<PluginAction | null>(null);
  const [confirmingUninstall, setConfirmingUninstall] = useState(false);
  const [result, setResult] = useState<NativePluginResult | null>(null);
  const [busy, setBusy] = useState(false);
  const writing = useRef(false);
  const plugin = inventory.data?.plugins.find((p) => p.id === id);
  const blocked = busy || inventory.isFetching || !inventory.isSuccess || inventory.data.busy || !plugin;

  async function runAction(nextAction: PluginAction) {
    if (blocked || writing.current) return;
    writing.current = true;
    setBusy(true);
    setBusyAction(nextAction);
    setResult(null);
    let value: NativePluginResult;
    try {
      value = await applyNativePlugin(worker, agent, { action: nextAction, target: id, confirmed: true });
    } catch (error) {
      value = uncertainPluginResult(error);
    }
    setResult(value);
    setConfirmingUninstall(false);
    const label = actionLabels[nextAction];
    const pluginName = plugin?.name ?? id;
    if (feedback) {
      feedback.report({
        kind: 'plugins',
        workerId: worker,
        workerName,
        operationId: `local-plugin-${nextAction}-${Date.now()}`,
        label: `${label} ${AGENT_LABELS[agent]} 插件「${pluginName}」`,
        outcome: pluginOutcome(value, `已${label} ${AGENT_LABELS[agent]} 插件「${pluginName}」，新会话生效。`),
      });
    } else {
      if (value.status === 'completed') toast.success(`已${label} ${AGENT_LABELS[agent]} 插件「${pluginName}」`);
      else if (value.status === 'failed') toast.error(value.reason || `${label}失败`);
      else toast.warning(value.reason || `${label}结果待确认`);
    }
    try {
      await inventory.refetch();
    } finally {
      writing.current = false;
      setBusy(false);
      setBusyAction(null);
    }
  }

  return (
    <Dialog title={`管理插件 · ${plugin?.name ?? id}`} dismissDisabled={busy} onDismiss={onClose}>
      <div className="stack">
        <div className="kv-grid">
          <Field label="Agent">{AGENT_LABELS[agent]}</Field>
          <Field label="插件 ID"><code>{id}</code></Field>
          <Field label="实际版本">{plugin?.version || (inventory.isSuccess && !plugin ? '未安装' : '未知')}</Field>
          <Field label="插件状态">{!inventory.isSuccess ? '未确认' : !plugin ? '未安装' : plugin.enabled === undefined ? '未知' : plugin.enabled ? '启用' : '停用'}</Field>
          <Field label="原生来源"><span className="mono">{plugin?.source || '—'}</span></Field>
        </div>
        <ErrorBanner error={inventory.error} />
        {confirmingUninstall && !result ? (
          <FeedbackBanner tone="warning">
            确认卸载 {AGENT_LABELS[agent]} 插件「{plugin?.name ?? id}」？将从当前环境的原生插件目录移除，新会话生效。
          </FeedbackBanner>
        ) : null}
        {!feedback ? <PluginResultBanner value={result} /> : null}
        <div className="dialog-actions">
          {confirmingUninstall && !result ? (
            <>
              <button
                type="button"
                className="btn"
                disabled={busy}
                onClick={() => setConfirmingUninstall(false)}
              >
                取消
              </button>
              <ActionButton
                label="确认卸载"
                busyLabel="卸载中…"
                variant="danger"
                tone="danger"
                size="default"
                disabled={blocked}
                busy={busy && busyAction === 'uninstall'}
                onClick={() => runAction('uninstall')}
              />
            </>
          ) : (
            <>
              <button type="button" className="btn" disabled={busy} onClick={onClose}>{result ? '关闭' : '取消'}</button>
              {result ? (
                <button type="button" className="btn" disabled={busy || inventory.isFetching} onClick={() => void inventory.refetch()}>
                  刷新原生状态
                </button>
              ) : (
                <>
                  {(['plugin-enable', 'plugin-disable', 'update'] as const)
                    .filter((a) => a !== 'update' || agent === 'omp')
                    .map((a) => (
                      <button type="button" key={a} className="btn" disabled={blocked} onClick={() => void runAction(a)}>
                        {busy && busyAction === a ? '处理中…' : actionLabels[a]}
                      </button>
                    ))}
                  <button
                    type="button"
                    className="btn btn-danger"
                    disabled={blocked}
                    onClick={() => setConfirmingUninstall(true)}
                  >
                    卸载
                  </button>
                </>
              )}
            </>
          )}
        </div>
      </div>
    </Dialog>
  );
}
