import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQueries, useQuery } from '@tanstack/react-query';
import { queryKeys } from '@/api/queryKeys';
import { listResidentAgents } from '@/features/runtime-assets/api';
import { useOptionalAssemblyFeedback } from '@/app/AssemblyFeedback';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading } from '@/components/Layout';
import { ConfirmDialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { applyNativePlugin, listNativePlugins, reviewNativeHook } from './api';
import type { Agent, NativeHookReview, NativePluginInventory, NativePluginResult, PluginEntry, PluginSource } from './api';
import {
  AGENT_LABELS,
  HookInspectorDialog,
  HookTrustDialog,
  PluginApplyDialog,
  PluginMaintenanceDialog,
  PluginPickerDialog,
  PluginResultBanner,
  RESULT_LABELS,
  pluginOutcome,
  uncertainPluginResult,
  type HookChange,
  type HookGroup,
} from './PluginDialogs';

export { PluginApplyDialog } from './PluginDialogs';

export function PluginPanel({
  id,
  workerName,
  running,
  agents,
}: {
  id: string;
  workerName?: string;
  running: boolean;
  agents: string[];
}) {
  return (
    <NativeCards
      key={`${id}:${running}:${agents.join(',')}`}
      id={id}
      workerName={workerName}
      running={running}
      agents={agents}
    />
  );
}

function NativeCards({
  id,
  workerName,
  running,
  agents,
}: {
  id: string;
  workerName?: string;
  running: boolean;
  agents: string[];
}) {
  const toast = useToast();
  const feedback = useOptionalAssemblyFeedback();
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
  });
  const installed = (residentAgentsQuery.data ?? [])
    .filter((item) => item.capabilities.plugins)
    .map((item) => item.id)
    .filter((agent) => agents.includes(agent));
  const inventories = useQueries({
    queries: installed.map((agent) => ({
      queryKey: ['native-plugins', id, agent],
      queryFn: () => listNativePlugins(id, agent),
      enabled: running,
      refetchOnWindowFocus: false,
    })),
  });
  const [choosing, setChoosing] = useState(false);
  const [applying, setApplying] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [draft, setDraft] = useState<HookChange | null>(null);
  const [filter, setFilter] = useState('');
  const [pluginDetail, setPluginDetail] = useState<{ agent: Agent; id: string } | null>(null);
  const [confirmUninstall, setConfirmUninstall] = useState<{ agent: Agent; plugin: NativePluginInventory['plugins'][number] } | null>(null);
  const [hookPlugin, setHookPlugin] = useState<{ agent: Agent; pluginId: string } | null>(null);
  const [review, setReview] = useState<NativeHookReview | null>(null);
  const [reviewing, setReviewing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [uninstallingKey, setUninstallingKey] = useState<string | null>(null);
  const [result, setResult] = useState<NativePluginResult | null>(null);
  const [error, setError] = useState<unknown>(null);
  const active = useRef(true);
  const writing = useRef(false);
  const sequence = useRef(0);

  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
      sequence.current++;
    };
  }, []);

  const locked = busy || reviewing || !running || inventories.some((query) => !query.isSuccess || query.isFetching || query.data?.busy);
  const allRows = inventories.flatMap((query, index) => (query.data ? [{ agent: installed[index], data: query.data }] : []));
  const rows = allRows.filter(({ agent }) => !filter || agent === filter);
  const detailInventory = pluginDetail && inventories[installed.indexOf(pluginDetail.agent)];

  const publicLabel = (data: NativePluginInventory | undefined, pluginId: string) => {
    const selection = data?.publicSelections?.[pluginId];
    if (!selection) return null;
    const status = selection.status === 'completed' ? '' : ` · ${RESULT_LABELS[selection.status]}`;
    return <span className="muted small">团队共享选用 · v{selection.version}{status}</span>;
  };

  const loading = running && (residentAgentsQuery.isPending || inventories.some((query) => query.isPending));
  const fetching = residentAgentsQuery.isFetching || inventories.some((query) => query.isFetching);
  const hookGroups: HookGroup[] = rows.flatMap(({ agent, data }) => {
    const groups = new Map<string, HookGroup>();
    const seen = new Set<string>();
    for (const hook of data.hooks ?? []) {
      if (seen.has(hook.key)) continue;
      seen.add(hook.key);
      let group = groups.get(hook.pluginId);
      if (!group) {
        group = {
          agent,
          pluginId: hook.pluginId,
          name: data.plugins.find((plugin) => plugin.id === hook.pluginId)?.name ?? hook.pluginId,
          hooks: [],
        };
        groups.set(hook.pluginId, group);
      }
      group.hooks.push(hook);
    }
    return [...groups.values()];
  });

  const selectedHooks = hookGroups.find((group) => group.agent === hookPlugin?.agent && group.pluginId === hookPlugin.pluginId);

  function refresh() {
    if (residentAgentsQuery.isError || !residentAgentsQuery.data) {
      void residentAgentsQuery.refetch();
      return;
    }
    inventories.forEach((query) => {
      void query.refetch();
    });
  }

  function dismiss() {
    if (writing.current) return;
    sequence.current++;
    setDraft(null);
    setReview(null);
    setReviewing(false);
    setError(null);
  }

  function open(agent: Agent, request: HookChange['request']) {
    setError(null);
    setResult(null);
    setReview(null);
    setDraft({ agent, request });
  }

  function showHooks(agent: Agent, pluginId: string) {
    setError(null);
    setResult(null);
    setHookPlugin({ agent, pluginId });
  }

  async function inspect(agent: Agent, hook: NativePluginInventory['hooks'][number]) {
    if (locked || !hook.currentHash) return;
    const current = ++sequence.current;
    open(agent, { action: 'trust', key: hook.key, currentHash: hook.currentHash, confirmed: true });
    setReviewing(true);
    try {
      const value = await reviewNativeHook(id, agent, hook.key, hook.currentHash);
      if (!active.current || sequence.current !== current) return;
      if (value.key !== hook.key || value.currentHash !== hook.currentHash) throw new Error('原生 Hook 已变化，请刷新。');
      setReview(value);
    } catch (err) {
      if (active.current && current === sequence.current) setError(err);
    } finally {
      if (active.current && current === sequence.current) setReviewing(false);
    }
  }

  async function apply(change = draft) {
    if (!change || locked || writing.current || (draft && result) || (change.request.action === 'trust' && !review)) return;
    writing.current = true;
    setBusy(true);
    setResult(null);
    setError(null);
    const doneLabels: Record<HookChange['request']['action'], string> = {
      trust: '信任 Hook',
      untrust: '撤销 Hook 信任',
      enable: '启用 Hook',
      disable: '停用 Hook',
    };
    const actionLabel = doneLabels[change.request.action];
    try {
      const value = await applyNativePlugin(id, change.agent, change.request);
      if (feedback) {
        feedback.report({
          kind: 'plugins',
          workerId: id,
          workerName,
          operationId: `local-hook-${change.request.action}-${Date.now()}`,
          label: `${AGENT_LABELS[change.agent]} · ${actionLabel}`,
          outcome: pluginOutcome(value, `已${actionLabel}，新会话生效。`),
        });
      } else {
        if (value.status === 'completed') toast.success(`已${actionLabel}`);
        else if (value.status === 'failed') toast.error(value.reason || '操作失败');
        else toast.warning(value.reason || '操作结果待确认');
      }
      if (active.current) {
        setResult(value);
        if (value.status === 'completed' && value.native === 'succeeded' && value.persistence === 'succeeded') {
          setDraft(null);
          setReview(null);
        }
      }
    } catch (err) {
      const uncertainValue = uncertainPluginResult(err);
      if (feedback) {
        feedback.report({
          kind: 'plugins',
          workerId: id,
          workerName,
          operationId: `local-hook-${change.request.action}-err-${Date.now()}`,
          label: `${AGENT_LABELS[change.agent]} · ${actionLabel}`,
          outcome: pluginOutcome(uncertainValue),
        });
      } else {
        toast.error(err instanceof Error ? err.message : '操作失败');
      }
      if (active.current) {
        setResult(uncertainValue);
        setConfirmUninstall(null);
        if (!feedback) setError(err);
      }
    } finally {
      writing.current = false;
      if (active.current) {
        setBusy(false);
        void inventories[installed.indexOf(change.agent)].refetch();
      }
    }
  }

  async function uninstallFromRow(agent: Agent, plugin: NativePluginInventory['plugins'][number]) {
    if (locked || writing.current) return;
    const key = `${agent}:${plugin.id}`;
    writing.current = true;
    setBusy(true);
    setUninstallingKey(key);
    setResult(null);
    setError(null);
    try {
      const value = await applyNativePlugin(id, agent, { action: 'uninstall', target: plugin.id, confirmed: true });
      if (feedback) {
        feedback.report({
          kind: 'plugins',
          workerId: id,
          workerName,
          operationId: `local-plugin-uninstall-${Date.now()}`,
          label: `卸载 ${AGENT_LABELS[agent]} 插件「${plugin.name}」`,
          outcome: pluginOutcome(value, `已卸载 ${AGENT_LABELS[agent]} 插件「${plugin.name}」，新会话生效。`),
        });
      } else {
        if (value.status === 'completed') toast.success(`已卸载 ${AGENT_LABELS[agent]} 插件「${plugin.name}」`);
        else if (value.status === 'failed') toast.error(value.reason || `卸载插件「${plugin.name}」失败`);
        else toast.warning(value.reason || '卸载结果待确认');
      }
      if (active.current) {
        setResult(value);
        setConfirmUninstall(null);
      }
    } catch (err) {
      const uncertainValue = uncertainPluginResult(err);
      if (feedback) {
        feedback.report({
          kind: 'plugins',
          workerId: id,
          workerName,
          operationId: `local-plugin-uninstall-err-${Date.now()}`,
          label: `卸载 ${AGENT_LABELS[agent]} 插件「${plugin.name}」`,
          outcome: pluginOutcome(uncertainValue),
        });
      } else {
        toast.error(err instanceof Error ? err.message : `卸载插件「${plugin.name}」失败`);
      }
      if (active.current) {
        setResult(uncertainValue);
        setConfirmUninstall(null);
        if (!feedback) setError(err);
      }
    } finally {
      writing.current = false;
      if (active.current) {
        setBusy(false);
        setUninstallingKey(null);
        void inventories[installed.indexOf(agent)].refetch();
      }
    }
  }

  const refreshButton = (
    <button
      type="button"
      className="btn btn-ghost btn-icon-only btn-small"
      aria-label="刷新 Plugin 和 Hook"
      title="刷新 Plugin 和 Hook"
      disabled={!running || busy || fetching}
      onClick={refresh}
    >
      <Icon name="refresh" size={14} className={fetching ? 'spin' : undefined} />
    </button>
  );

  return (
    <div className="stack">
      <section className="card stack">
        <div className="section-head">
          <h3>Plugin</h3>
          <div className="row">
            <Link className="btn btn-ghost btn-small" to="/plugins">管理配置</Link>
            {refreshButton}
            <button
              type="button"
              className="btn btn-primary btn-small"
              disabled={locked || !installed.length}
              onClick={() => setChoosing(true)}
            >
              <Icon name="plus" size={14} />应用
            </button>
          </div>
        </div>
        <div className="page-toolbar">
          <div className="toolbar-group">
            <SelectMenu
              ariaLabel="筛选已安装 Agent"
              value={filter}
              disabled={busy}
              options={[{ value: '', label: '全部 Agent' }, ...installed.map((agent) => ({ value: agent, label: AGENT_LABELS[agent] }))]}
              onChange={setFilter}
            />
          </div>
        </div>
        <ErrorBanner error={residentAgentsQuery.error ?? inventories.find((query) => query.error)?.error ?? (!draft ? error : null)} />
        {!feedback && !hookPlugin && !draft ? <PluginResultBanner value={result} /> : null}
        {!running ? (
          <p className="muted">环境未运行</p>
        ) : loading ? (
          <Loading />
        ) : residentAgentsQuery.isError && !residentAgentsQuery.data ? null : !installed.length ? (
          <p className="muted">没有可配置的 Agent</p>
        ) : !rows.some(({ data }) => data.plugins.length) ? (
          <EmptyState icon="package" compact>
            <h3>{inventories.some((query) => query.isError) ? '安装清单未确认' : '暂无 Plugin'}</h3>
          </EmptyState>
        ) : (
          <ul className="resource-list bounded-card-list" aria-label="已安装 Plugin">
            {rows.flatMap(({ agent, data }) =>
              (data.plugins ?? []).map((plugin) => (
                <li className="resource-row" data-agent={agent} key={`${agent}:${plugin.id}`}>
                  <div className="row flex-1" style={{ gap: 10, flexWrap: 'nowrap' }}>
                    <span className="skill-icon-badge" style={{ width: 30, height: 30 }}>
                      <Icon name="package" size={15} />
                    </span>
                    <div className="stack-sm flex-1" style={{ gap: 4 }}>
                      <button
                        type="button"
                        className="table-primary-btn"
                        onClick={() => setPluginDetail({ agent, id: plugin.id })}
                      >
                        <strong className="truncate" style={{ maxWidth: '100%' }}>
                          {plugin.name}
                        </strong>
                      </button>
                      <div className="row" style={{ gap: 6 }}>
                        <span className="chip">{AGENT_LABELS[agent]}</span>
                        {plugin.version ? <span className="chip mono">{plugin.version}</span> : null}
                        <span className={`badge ${plugin.enabled === true ? 'badge-ok' : plugin.enabled === undefined ? 'badge-warn' : 'badge-neutral'}`}>
                          {plugin.enabled === true ? <Icon name="check" size={12} /> : <span className="badge-dot" aria-hidden="true" />}
                          {plugin.enabled === undefined ? '状态未知' : plugin.enabled ? '启用' : '停用'}
                        </span>
                        {publicLabel(data, plugin.id)}
                      </div>
                    </div>
                  </div>
                  <div className="table-actions">
                    <button type="button" className="btn btn-ghost btn-small" disabled={locked} onClick={() => setPluginDetail({ agent, id: plugin.id })}>
                      管理
                    </button>
                    <ActionButton
                      label="卸载"
                      busyLabel="卸载中…"
                      icon="trash"
                      ariaLabel={`卸载 ${AGENT_LABELS[agent]} ${plugin.name}`}
                      busy={uninstallingKey === `${agent}:${plugin.id}`}
                      disabled={locked || uninstallingKey !== null}
                      onClick={() => setConfirmUninstall({ agent, plugin })}
                    />
                  </div>
                </li>
              )),
            )}
          </ul>
        )}
      </section>
      <section className="card stack">
        <div className="section-head">
          <h3>Hook</h3>
          {refreshButton}
        </div>
        {!running ? (
          <p className="muted">环境未运行</p>
        ) : loading ? (
          <Loading />
        ) : (
          <>
            <ErrorBanner error={inventories.find((query) => query.error)?.error} />
            {hookGroups.length ? (
              <div className="table-wrap">
                <table className="table">
                  <thead>
                    <tr>
                      <th>Plugin</th>
                      <th>Agent</th>
                      <th>Hook</th>
                      <th className="col-actions" aria-label="操作" />
                    </tr>
                  </thead>
                  <tbody>
                    {hookGroups.map((group) => (
                      <tr key={`${group.agent}:${group.pluginId}`}>
                        <td>
                          <div className="row" style={{ gap: 10 }}>
                            <span className="skill-icon-badge"><Icon name="code" size={16} /></span>
                            <button
                              type="button"
                              onClick={() => showHooks(group.agent, group.pluginId)}
                              style={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: 2, padding: 0, border: 0, background: 'transparent', textAlign: 'left' }}
                            >
                              <strong>{group.name}</strong>
                              {group.name !== group.pluginId ? <span className="muted small mono">{group.pluginId}</span> : null}
                              {publicLabel(rows.find(({ agent }) => agent === group.agent)?.data, group.pluginId)}
                            </button>
                          </div>
                        </td>
                        <td><span className="chip">{AGENT_LABELS[group.agent]}</span></td>
                        <td><span className="chip">{group.hooks.length} {group.agent === 'omp' ? '个入口' : '个 Hook'}</span></td>
                        <td className="col-actions">
                          <button type="button" className="btn btn-ghost btn-small" onClick={() => showHooks(group.agent, group.pluginId)}>
                            <Icon name="code" size={14} />查看
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            ) : (
              <EmptyState icon="code" compact>
                <h3>{inventories.some((query) => query.isError) || rows.some(({ data }) => data.hookDiscovery === 'unknown') ? 'Hook 清单未确认' : '暂无 Hook'}</h3>
              </EmptyState>
            )}
            {rows.some(({ data }) => data.hookDiscovery === 'unknown') ? (
              <div className="row">
                {rows.filter(({ data }) => data.hookDiscovery === 'unknown').map(({ agent, data }) => (
                  <span className="badge badge-warn" key={agent} title={data.reason}>
                    <span className="badge-dot" aria-hidden="true" />
                    {AGENT_LABELS[agent]} · 清单未确认
                  </span>
                ))}
              </div>
            ) : null}
          </>
        )}
      </section>
      {selectedHooks && !draft ? (
        <HookInspectorDialog
          group={selectedHooks}
          locked={locked}
          busy={busy}
          error={error}
          result={feedback ? null : result}
          onInspect={(agent, hook) => void inspect(agent, hook)}
          onApply={(change) => void apply(change)}
          onDismiss={() => {
            if (!writing.current) {
              setHookPlugin(null);
              setResult(null);
              setError(null);
            }
          }}
        />
      ) : null}
      {choosing ? (
        <PluginPickerDialog
          agents={installed}
          onSelect={(selection) => {
            setApplying(selection);
            setChoosing(false);
          }}
          onClose={() => setChoosing(false)}
        />
      ) : null}
      {applying ? (
        <PluginApplyDialog
          source={applying.source}
          plugin={applying.plugin}
          worker={id}
          workerName={workerName}
          onClose={() => setApplying(null)}
        />
      ) : null}
      {pluginDetail && detailInventory ? (
        <PluginMaintenanceDialog
          key={`${pluginDetail.agent}:${pluginDetail.id}`}
          worker={id}
          workerName={workerName}
          agent={pluginDetail.agent}
          id={pluginDetail.id}
          inventory={detailInventory}
          onClose={() => setPluginDetail(null)}
        />
      ) : null}
      {draft ? (
        <HookTrustDialog
          draft={draft}
          review={review}
          reviewing={reviewing}
          busy={busy}
          locked={locked}
          error={error}
          result={feedback ? null : result}
          onConfirm={() => void apply()}
          onDismiss={dismiss}
        />
      ) : null}
      {confirmUninstall ? (
        <ConfirmDialog
          title={`卸载插件「${confirmUninstall.plugin.name}」？`}
          description={`将从当前常驻环境的 ${AGENT_LABELS[confirmUninstall.agent]} 原生插件目录移除该插件，新会话生效。`}
          confirmLabel="确认卸载"
          busyLabel="卸载中…"
          tone="danger"
          busy={uninstallingKey === `${confirmUninstall.agent}:${confirmUninstall.plugin.id}`}
          onConfirm={() => uninstallFromRow(confirmUninstall.agent, confirmUninstall.plugin)}
          onCancel={() => setConfirmUninstall(null)}
        />
      ) : null}
    </div>
  );
}
