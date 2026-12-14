import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQueries, useQuery, useQueryClient, type UseQueryResult } from '@tanstack/react-query';
import { ApiError } from '../../api/client';
import { ActionButton, Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SearchInput, SelectMenu, ToggleSwitch, useToast } from '../../shared/ui';
import { injectionTargets } from '../../api/containers';
import { applyNativePlugin, installLibraryPlugin, listNativePlugins, listPluginSources, reviewNativeHook } from './plugins-api';
import type { Agent, NativeHookReview, NativePluginInventory, NativePluginRequest, NativePluginResult, PluginEntry, PluginSource } from './plugins-api';

const labels = { codex: 'Codex', omp: 'OMP' };
const resultLabels = { completed: '已完成', partial: '原生操作完成 · 持久化未知', unknown: '结果未知', failed: '失败' };

function uncertain(error: unknown): NativePluginResult {
  const rejected = error instanceof ApiError && error.status >= 400 && error.status < 500 && error.status !== 408;
  return { status: rejected ? 'failed' : 'unknown', native: rejected ? 'failed' : 'unknown', persistence: 'unknown', reason: rejected ? error.message : '请求结果未确认', effect: 'new-session' };
}

function Result({ value }: { value: NativePluginResult | null }) {
  if (!value) return null;
  const tone = value.status === 'completed' ? 'badge-ok' : value.status === 'failed' ? 'badge-error' : 'badge-warn';
  return (
    <div role="status" className="card-subtle row">
      <span className={`badge ${tone}`}>
        <span className="badge-dot" aria-hidden="true" />
        {resultLabels[value.status]}
      </span>
      {value.reason ? <span className="muted small">{value.reason}</span> : null}
    </div>
  );
}

export function PluginApplyDialog({ source, plugin, worker, onClose }: { source: PluginSource; plugin: PluginEntry; worker?: string; onClose: () => void }) {
  const toast = useToast();
  const environments = useQuery({ ...injectionTargets, enabled: !worker });
  const [selected, setSelected] = useState(worker ?? '');
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<NativePluginResult | null>(null);
  const client = useQueryClient();
  const writing = useRef(false);
  const active = useRef(true);
  useEffect(() => { active.current = true; return () => { active.current = false; }; }, []);
  const workers = (environments.data ?? []).filter((item) => item.status === 'running' && item.agents?.includes(source.agent));
  const target = worker ?? workers.find((item) => item.id === selected)?.id;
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
      value = uncertain(error);
    }
    void client.invalidateQueries({ queryKey: inventoryKey, exact: true });
    if (value.status === 'completed') toast.success(`已应用 Plugin「${plugin.name}」`);
    else if (value.status === 'failed') toast.error(value.reason || `应用 Plugin「${plugin.name}」失败`);
    else toast.warning(value.reason || 'Plugin 应用结果待确认');
    if (active.current) setResult(value);
    writing.current = false;
    if (active.current) setBusy(false);
  }

  return (
    <Dialog title={`应用 Plugin · ${plugin.name}`} onDismiss={() => { if (!writing.current) onClose(); }} dismissDisabled={busy}>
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
          <Field label="Agent">{labels[source.agent]}</Field>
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
        <Result value={result} />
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

type HookChange = { agent: Agent; request: NativePluginRequest & { action: 'trust' | 'untrust' | 'enable' | 'disable' } };

export function PluginPanel({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
  return <NativeCards key={`${id}:${running}:${agents.join(',')}`} id={id} running={running} agents={agents} />;
}

function NativeCards({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
  const toast = useToast();
  const installed = (['codex', 'omp'] as const).filter((agent) => agents.includes(agent));
  const inventories = useQueries({
    queries: installed.map((agent) => ({
      queryKey: ['native-plugins', id, agent],
      queryFn: () => listNativePlugins(id, agent),
      enabled: running,
      refetchOnWindowFocus: false,
    })),
  });
  const [choosing, setChoosing] = useState(false);
  const libraries = useQueries({
    queries: installed.map((agent) => ({
      queryKey: ['plugin-sources', agent],
      queryFn: () => listPluginSources(agent),
      enabled: choosing,
    })),
  });
  const [keyword, setKeyword] = useState('');
  const [applying, setApplying] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [draft, setDraft] = useState<HookChange | null>(null);
  const [filter, setFilter] = useState('');
  const [pluginDetail, setPluginDetail] = useState<{ agent: Agent; id: string } | null>(null);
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

  useEffect(() => { active.current = true; return () => { active.current = false; sequence.current++; }; }, []);

  const locked = busy || reviewing || !running || inventories.some((query) => !query.isSuccess || query.isFetching || query.data?.busy);
  const allRows = inventories.flatMap((query, index) => query.data ? [{ agent: installed[index], data: query.data }] : []);
  const rows = allRows.filter(({ agent }) => !filter || agent === filter);
  const detailInventory = pluginDetail && inventories[installed.indexOf(pluginDetail.agent)];

  const publicLabel = (data: NativePluginInventory | undefined, pluginId: string) => {
    const selection = data?.publicSelections?.[pluginId];
    if (!selection) return null;
    const status = selection.status === 'completed' ? '' : ` · ${resultLabels[selection.status]}`;
    return <span className="muted small">团队共享选用 · v{selection.version}{status}</span>;
  };

  const loading = running && inventories.some((query) => query.isPending);
  const hookGroups = rows.flatMap(({ agent, data }) => {
    const groups = new Map<string, { agent: Agent; pluginId: string; name: string; hooks: NativePluginInventory['hooks'] }>();
    const seen = new Set<string>();
    for (const hook of data.hooks ?? []) {
      if (seen.has(hook.key)) continue;
      seen.add(hook.key);
      let group = groups.get(hook.pluginId);
      if (!group) {
        group = { agent, pluginId: hook.pluginId, name: data.plugins.find((plugin) => plugin.id === hook.pluginId)?.name ?? hook.pluginId, hooks: [] };
        groups.set(hook.pluginId, group);
      }
      group.hooks.push(hook);
    }
    return [...groups.values()];
  });

  const selectedHooks = hookGroups.find((group) => group.agent === hookPlugin?.agent && group.pluginId === hookPlugin.pluginId);
  const events = new Map<string, NativePluginInventory['hooks']>();
  for (const hook of selectedHooks?.hooks.sort((a, b) => (a.displayOrder ?? 0) - (b.displayOrder ?? 0)) ?? []) {
    const handlers = events.get(hook.eventName);
    if (handlers) handlers.push(hook);
    else events.set(hook.eventName, [hook]);
  }

  function refresh() {
    inventories.forEach((query) => { void query.refetch(); });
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
    try {
      const value = await applyNativePlugin(id, change.agent, change.request);
      if (value.status === 'completed') {
        const doneLabels: Record<HookChange['request']['action'], string> = {
          trust: '已信任 Hook',
          untrust: '已撤销 Hook 信任',
          enable: '已启用 Hook',
          disable: '已停用 Hook',
        };
        toast.success(doneLabels[change.request.action]);
      } else if (value.status === 'failed') {
        toast.error(value.reason || '操作失败');
      } else {
        toast.warning(value.reason || '操作结果待确认');
      }
      if (active.current) {
        setResult(value);
        if (value.status === 'completed' && value.native === 'succeeded' && value.persistence === 'succeeded') {
          setDraft(null);
          setReview(null);
        }
      }
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '操作失败');
      if (active.current) {
        setResult(uncertain(err));
        setError(err);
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
      if (value.status === 'completed') toast.success(`已卸载 ${labels[agent]} 插件「${plugin.name}」`);
      else if (value.status === 'failed') toast.error(value.reason || `卸载插件「${plugin.name}」失败`);
      else toast.warning(value.reason || '卸载结果待确认');
      if (active.current) setResult(value);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : `卸载插件「${plugin.name}」失败`);
      if (active.current) {
        setResult(uncertain(err));
        setError(err);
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
      disabled={!running || busy || inventories.some((query) => query.isFetching)}
      onClick={refresh}
    >
      <Icon name="refresh" size={14} className={inventories.some((query) => query.isFetching) ? 'spin' : undefined} />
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
              onClick={() => { setKeyword(''); setChoosing(true); }}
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
              options={[{ value: '', label: '全部 Agent' }, ...installed.map((agent) => ({ value: agent, label: labels[agent] }))]}
              onChange={setFilter}
            />
          </div>
        </div>
        <ErrorBanner error={inventories.find((query) => query.error)?.error ?? (!draft ? error : null)} />
        {!hookPlugin && !draft ? <Result value={result} /> : null}
        {!running ? (
          <p className="muted">环境未运行</p>
        ) : loading ? (
          <Loading />
        ) : !installed.length ? (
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
                  <div className="row" style={{ gap: 10, minWidth: 0, flex: 1, flexWrap: 'nowrap' }}>
                    <span className="skill-icon-badge" style={{ width: 30, height: 30 }}>
                      <Icon name="package" size={15} />
                    </span>
                    <div className="stack-sm" style={{ gap: 4, minWidth: 0, flex: 1 }}>
                      <button
                        type="button"
                        className="table-primary-btn"
                        onClick={() => setPluginDetail({ agent, id: plugin.id })}
                      >
                        <strong style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', maxWidth: '100%' }}>
                          {plugin.name}
                        </strong>
                      </button>
                      <div className="row" style={{ gap: 6 }}>
                        <span className="chip">{labels[agent]}</span>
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
                      ariaLabel={`卸载 ${labels[agent]} ${plugin.name}`}
                      busy={uninstallingKey === `${agent}:${plugin.id}`}
                      disabled={locked || uninstallingKey !== null}
                      onClick={() => uninstallFromRow(agent, plugin)}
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
                        <td><span className="chip">{labels[group.agent]}</span></td>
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
                    {labels[agent]} · 清单未确认
                  </span>
                ))}
              </div>
            ) : null}
          </>
        )}
      </section>
      {selectedHooks && !draft ? (
        <Dialog
          title={`${selectedHooks.name} · Hook`}
          onDismiss={() => { if (!writing.current) { setHookPlugin(null); setResult(null); setError(null); } }}
          dismissDisabled={busy}
          wide
        >
          <div className="stack">
            <div className="row">
              <span className="chip">{labels[selectedHooks.agent]}</span>
              <span className="chip">{selectedHooks.hooks.length} {selectedHooks.agent === 'omp' ? '个入口' : '个 Hook'}</span>
              {selectedHooks.agent === 'omp' ? (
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
                      {selectedHooks.agent === 'codex' ? (
                        <div className="section-head">
                          <div className="row">
                            <span className={`badge ${managed ? 'badge-neutral' : hook.trustStatus === 'trusted' ? 'badge-ok' : 'badge-warn'}`}>
                              {hook.trustStatus === 'trusted' ? <Icon name="check" size={12} /> : <span className="badge-dot" aria-hidden="true" />}
                              {managed ? '受管理 · 只读' : hook.trustStatus === 'trusted' ? '已信任' : hook.trustStatus === 'modified' ? '内容已变化' : hook.trustStatus === 'untrusted' ? '待审阅' : hook.trustStatus}
                            </span>
                            {!managed && ['untrusted', 'modified'].includes(hook.trustStatus) ? (
                              <button type="button" className="btn btn-small" disabled={locked || !hook.currentHash} onClick={() => void inspect(selectedHooks.agent, hook)}>
                                审阅并信任
                              </button>
                            ) : !managed && hook.trustStatus === 'trusted' ? (
                              <ActionButton
                                label="撤销信任"
                                busyLabel="撤销中…"
                                disabled={locked || !hook.currentHash}
                                onClick={() => apply({ agent: selectedHooks.agent, request: { action: 'untrust', key: hook.key, currentHash: hook.currentHash, confirmed: true } })}
                              />
                            ) : null}
                          </div>
                          <ToggleSwitch
                            label="启用"
                            checked={hook.enabled === true}
                            disabled={locked || !!managed || hook.trustStatus !== 'trusted' || hook.enabled === undefined || !hook.currentHash}
                            onCheckedChange={(checked) => {
                              void apply({ agent: selectedHooks.agent, request: { action: checked ? 'enable' : 'disable', key: hook.key, currentHash: hook.currentHash, confirmed: true } });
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
            <Result value={result} />
          </div>
        </Dialog>
      ) : null}
      {choosing ? (
        <Dialog title="选择 Plugin" onDismiss={() => setChoosing(false)}>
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
                          onClick={() => { setApplying({ source, plugin }); setChoosing(false); }}
                        >
                          <span className="row" style={{ gap: 10 }}>
                            <span className="skill-icon-badge"><Icon name="package" size={16} /></span>
                            <span className="stack-sm" style={{ gap: 2 }}>
                              <strong>{plugin.name}</strong>
                              <span className="muted small">{labels[source.agent]} · {source.name}</span>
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
              <button type="button" className="btn" onClick={() => setChoosing(false)}>取消</button>
            </div>
          </div>
        </Dialog>
      ) : null}
      {applying ? <PluginApplyDialog source={applying.source} plugin={applying.plugin} worker={id} onClose={() => setApplying(null)} /> : null}
      {pluginDetail && detailInventory ? (
        <PluginMaintenance
          key={`${pluginDetail.agent}:${pluginDetail.id}`}
          worker={id}
          agent={pluginDetail.agent}
          id={pluginDetail.id}
          inventory={detailInventory}
          onClose={() => setPluginDetail(null)}
        />
      ) : null}
      {draft ? (
        <Dialog
          title={draft.request.action === 'trust' ? '审阅并信任 Hook' : '撤销 Hook 信任'}
          onDismiss={dismiss}
          dismissDisabled={busy}
          wide={draft.request.action === 'trust'}
        >
          <div className="stack">
            <div className="row">
              <span className="chip">{labels[draft.agent]}</span>
              <span className="chip">新会话生效</span>
            </div>
            {draft.request.action === 'trust' ? (
              reviewing ? (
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
              ) : null
            ) : (
              <Field label="对象">{selectedHooks?.name ?? draft.request.key}</Field>
            )}
            <ErrorBanner error={error} />
            <Result value={result} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={dismiss}>{result ? '关闭' : '取消'}</button>
              <button
                type="button"
                className={draft.request.action === 'trust' ? 'btn btn-primary' : 'btn btn-danger'}
                disabled={locked || !!result || (draft.request.action === 'trust' && !review)}
                onClick={() => void apply()}
              >
                {busy ? '处理中…' : draft.request.action === 'trust' ? '确认信任' : '确认'}
              </button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </div>
  );
}

type PluginAction = 'plugin-enable' | 'plugin-disable' | 'update' | 'uninstall';
const actionLabels: Record<PluginAction, string> = { 'plugin-enable': '启用', 'plugin-disable': '停用', update: '更新插件', uninstall: '卸载' };

function PluginMaintenance({ worker, agent, id, inventory, onClose }: {
  worker: string; agent: Agent; id: string; inventory: UseQueryResult<NativePluginInventory>; onClose: () => void;
}) {
  const toast = useToast();
  const [busyAction, setBusyAction] = useState<PluginAction | null>(null);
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
      value = uncertain(error);
    }
    setResult(value);
    const label = actionLabels[nextAction];
    if (value.status === 'completed') toast.success(`已${label} ${labels[agent]} 插件「${plugin?.name ?? id}」`);
    else if (value.status === 'failed') toast.error(value.reason || `${label}失败`);
    else toast.warning(value.reason || `${label}结果待确认`);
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
          <Field label="Agent">{labels[agent]}</Field>
          <Field label="插件 ID"><code>{id}</code></Field>
          <Field label="实际版本">{plugin?.version || (inventory.isSuccess && !plugin ? '未安装' : '未知')}</Field>
          <Field label="插件状态">{!inventory.isSuccess ? '未确认' : !plugin ? '未安装' : plugin.enabled === undefined ? '未知' : plugin.enabled ? '启用' : '停用'}</Field>
          <Field label="原生来源"><span className="mono">{plugin?.source || '—'}</span></Field>
        </div>
        <ErrorBanner error={inventory.error} />
        <Result value={result} />
        <div className="dialog-actions">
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
              <ActionButton
                label="卸载"
                busyLabel="卸载中…"
                variant="danger"
                tone="danger"
                size="default"
                disabled={blocked}
                busy={busy && busyAction === 'uninstall'}
                onClick={() => runAction('uninstall')}
              />
            </>
          )}
        </div>
      </div>
    </Dialog>
  );
}
