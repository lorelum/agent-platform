import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQueries, useQuery } from '@tanstack/react-query';
import { ApiError } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu, ToggleSwitch } from '../../shared/ui';
import { listAllContainers } from '../environments/api';
import { applyNativePlugin, installLibraryPlugin, listNativePlugins, listPluginSources, reviewNativeHook } from './plugins-api';
import type { Agent, NativeHookReview, NativePluginInventory, NativePluginRequest, NativePluginResult, PluginEntry, PluginSource } from './plugins-api';
import './config-pages.css';

const labels = { codex: 'Codex', omp: 'OMP' };
const resultLabels = { completed: '已完成', partial: '原生操作完成 · 持久化未知', unknown: '结果未知', failed: '失败' };
function uncertain(error: unknown): NativePluginResult {
  const rejected = error instanceof ApiError && error.status >= 400 && error.status < 500 && error.status !== 408;
  return { status: rejected ? 'failed' : 'unknown', native: rejected ? 'failed' : 'unknown', persistence: 'unknown', reason: rejected ? error.message : '请求结果未确认', effect: 'new-session' };
}
function Result({ value }: { value: NativePluginResult | null }) {
  return value ? <div role="status" className="application-feedback"><span className={`badge ${value.status === 'completed' ? 'badge-ok' : value.status === 'failed' ? 'badge-error' : 'badge-warn'}`}>{resultLabels[value.status]}</span>{value.reason ? <span className="resource-meta">{value.reason}</span> : null}</div> : null;
}

export function PluginApplyDialog({ source, plugin, worker, workerAgents, onClose, onApplied }: { source: PluginSource; plugin: PluginEntry; worker?: string; workerAgents?: Agent[]; onClose: () => void; onApplied?: () => void }) {
  const environments = useQuery({ queryKey: ['containers', 'native-plugin-targets'], queryFn: listAllContainers, enabled: !worker });
  const catalogs = useQueries({ queries: (['codex', 'omp'] as const).map((agent) => ({ queryKey: ['plugin-sources', agent], queryFn: () => listPluginSources(agent) })) });
  const [selected, setSelected] = useState(worker ?? '');
  const [choices, setChoices] = useState<Partial<Record<Agent, { source: PluginSource; plugin: PluginEntry }>>>({ [source.agent]: { source, plugin } });
  const [busy, setBusy] = useState(false);
  const [results, setResults] = useState<Partial<Record<Agent, NativePluginResult>>>({});
  const [readbacks, setReadbacks] = useState<Partial<Record<Agent, NativePluginInventory>>>({});
  const [errors, setErrors] = useState<Partial<Record<Agent, unknown>>>({});
  const writing = useRef(false);
  const active = useRef(true);
  useEffect(() => { active.current = true; return () => { active.current = false; }; }, []);
  const workers = (environments.data ?? []).filter((item) => item.status === 'running' && item.agents?.includes(source.agent));
  const target = worker ?? workers.find((item) => item.id === selected)?.id;
  const agents = workerAgents ?? workers.find((item) => item.id === target)?.agents ?? [source.agent];
  const submitted = Object.keys(results).length > 0;
  async function refresh() {
    if (!target) return;
    for (const agent of ['codex', 'omp'] as const) {
      if (!choices[agent]) continue;
      try {
        const value = await listNativePlugins(target, agent);
        if (active.current) { setReadbacks((previous) => ({ ...previous, [agent]: value })); setErrors((previous) => ({ ...previous, [agent]: null })); }
      } catch (error) { if (active.current) setErrors((previous) => ({ ...previous, [agent]: error })); }
    }
    onApplied?.();
  }
  async function apply() {
    if (writing.current || !target || submitted) return;
    writing.current = true; setBusy(true);
    for (const agent of ['codex', 'omp'] as const) {
      const choice = choices[agent];
      if (!choice) continue;
      let value: NativePluginResult;
      try { value = await installLibraryPlugin(target, choice.source, choice.plugin); }
      catch (error) { value = uncertain(error); }
      if (active.current) setResults((previous) => ({ ...previous, [agent]: value }));
    }
    await refresh();
    writing.current = false;
    if (active.current) setBusy(false);
  }
  return <Dialog title={`安装 Plugin · ${plugin.name}`} onDismiss={() => { if (!writing.current) onClose(); }} dismissDisabled={busy}>
    <div className="stack">
      {worker ? <Field label="目标环境"><span className="mono">{worker}</span></Field> : <label className="form-field"><span>目标环境</span><SelectMenu ariaLabel="选择目标环境" value={selected} onChange={(value) => { setSelected(value); setChoices({ [source.agent]: { source, plugin } }); }} disabled={busy || submitted} placeholder="选择环境" searchable options={workers.map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}` }))} /></label>}
      {!worker ? <><ErrorBanner error={environments.error} />{environments.isPending ? <Loading /> : !workers.length ? <span className="muted">暂无可用环境</span> : null}</> : null}
      {(['codex', 'omp'] as const).filter((agent) => agents.includes(agent)).map((agent) => {
        const choice = choices[agent];
        const entries = catalogs.flatMap((query) => query.data?.items ?? []).filter((item) => item.agent === agent).flatMap((item) => item.plugins.map((entry) => ({ source: item, plugin: entry })));
        const installed = readbacks[agent]?.plugins.find((item) => item.id === choice?.plugin.id);
        return <section className="settings-section stack" key={agent}>
          <ToggleSwitch label={labels[agent]} checked={!!choice} disabled={busy || submitted || agent === source.agent || entries.length === 0} onCheckedChange={(checked) => setChoices((previous) => ({ ...previous, [agent]: checked ? entries[0] : undefined }))} />
          {choice ? <>
            {agent !== source.agent ? <SelectMenu ariaLabel={`${labels[agent]} Plugin`} value={`${choice.source.id}:${choice.plugin.id}`} disabled={busy || submitted} searchable options={entries.map((item) => ({ value: `${item.source.id}:${item.plugin.id}`, label: `${item.plugin.name} · ${item.source.name}` }))} onChange={(value) => setChoices((previous) => ({ ...previous, [agent]: entries.find((item) => `${item.source.id}:${item.plugin.id}` === value) }))} /> : null}
            <div className="field-grid">
              <Field label="Plugin">{choice.plugin.id}</Field><Field label="库快照版本">{choice.plugin.version || '—'}</Field>
              {choice.plugin.description ? <div className="span-2"><Field label="用途">{choice.plugin.description}</Field></div> : null}
              <div className="span-2"><Field label="来源"><span className="mono">{choice.source.url}</span></Field></div>
              {readbacks[agent] ? <><Field label="实际安装版本">{installed?.version || (installed ? '未知' : '未安装')}</Field><Field label="插件状态">{!installed ? '未安装' : installed.enabled === undefined ? '未知' : installed.enabled ? '启用' : '停用'}</Field>{installed ? <div className="span-2"><Field label="实际来源"><span className="mono">{installed.source}</span></Field></div> : null}</> : null}
            </div>
            <Result value={results[agent] ?? null} /><ErrorBanner error={errors[agent]} />
          </> : <ErrorBanner error={catalogs.find((_, index) => (index === 0 ? 'codex' : 'omp') === agent)?.error} />}
        </section>;
      })}
      <div className="field-grid"><Field label="生效">新会话</Field><Field label="执行权限">第三方代码 · Worker 用户权限 · 非沙箱</Field></div>
      <div className="dialog-actions">
        <button className="btn" disabled={busy} onClick={onClose}>{submitted ? '关闭' : '取消'}</button>
        {submitted ? <button className="btn" disabled={busy} onClick={() => void refresh()}>刷新原生状态</button> : <button className="btn btn-primary" disabled={busy || !target} onClick={() => void apply()}>{busy ? '安装中…' : '确认安装'}</button>}
      </div>
    </div>
  </Dialog>;
}

type HookChange = { agent: Agent; request: NativePluginRequest & { action: 'trust' | 'untrust' | 'enable' | 'disable' } };
export function PluginPanel({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
  return <NativeCards key={`${id}:${running}:${agents.join(',')}`} id={id} running={running} agents={agents} />;
}
function NativeCards({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
  const installed = (['codex', 'omp'] as const).filter((agent) => agents.includes(agent));
  const inventories = useQueries({ queries: installed.map((agent) => ({ queryKey: ['native-plugins', id, agent], queryFn: () => listNativePlugins(id, agent), enabled: running, refetchOnWindowFocus: false })) });
  const libraries = useQueries({ queries: installed.map((agent) => ({ queryKey: ['plugin-sources', agent], queryFn: () => listPluginSources(agent) })) });
  const [choosing, setChoosing] = useState(false);
  const [keyword, setKeyword] = useState('');
  const [applying, setApplying] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [draft, setDraft] = useState<HookChange | null>(null);
  const [filter, setFilter] = useState('');
  const [pluginDetail, setPluginDetail] = useState<{ agent: Agent; id: string } | null>(null);
  const [hookPlugin, setHookPlugin] = useState<{ agent: Agent; pluginId: string } | null>(null);
  const [review, setReview] = useState<NativeHookReview | null>(null);
  const [reviewing, setReviewing] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<NativePluginResult | null>(null);
  const [error, setError] = useState<unknown>(null);
  const active = useRef(true);
  const writing = useRef(false);
  const sequence = useRef(0);
  useEffect(() => { active.current = true; return () => { active.current = false; sequence.current++; }; }, []);
  const locked = busy || reviewing || !running || inventories.some((query) => !query.isSuccess || query.isFetching || query.data?.busy);
  const allRows = inventories.flatMap((query, index) => query.data ? [{ agent: installed[index], data: query.data }] : []);
  const rows = allRows.filter(({ agent }) => !filter || agent === filter);
  const loading = running && inventories.some((query) => query.isPending);
  const hookGroups = rows.flatMap(({ agent, data }) => {
    const groups = new Map<string, { agent: Agent; pluginId: string; name: string; hooks: NativePluginInventory['hooks'] }>();
    const seen = new Set<string>();
    for (const hook of data.hooks) {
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
  function refresh() { inventories.forEach((query) => { void query.refetch(); }); }
  function dismiss() { if (writing.current) return; sequence.current++; setDraft(null); setReview(null); setReviewing(false); setError(null); }
  function open(agent: Agent, request: HookChange['request']) { setError(null); setResult(null); setReview(null); setDraft({ agent, request }); }
  function showHooks(agent: Agent, pluginId: string) { setError(null); setResult(null); setHookPlugin({ agent, pluginId }); }
  async function inspect(agent: Agent, hook: NativePluginInventory['hooks'][number]) {
    if (locked || !hook.currentHash) return;
    const current = ++sequence.current;
    open(agent, { action: 'trust', key: hook.key, currentHash: hook.currentHash, confirmed: true }); setReviewing(true);
    try { const value = await reviewNativeHook(id, agent, hook.key, hook.currentHash); if (!active.current || sequence.current !== current) return; if (value.key !== hook.key || value.currentHash !== hook.currentHash) throw new Error('原生 Hook 已变化，请刷新。'); setReview(value); }
    catch (err) { if (active.current && current === sequence.current) setError(err); }
    finally { if (active.current && current === sequence.current) setReviewing(false); }
  }
  async function apply(change = draft) {
    if (!change || locked || writing.current || (draft && result) || (change.request.action === 'trust' && !review)) return;
    writing.current = true; setBusy(true); setResult(null); setError(null);
    try { const value = await applyNativePlugin(id, change.agent, change.request); if (active.current) { setResult(value); if (value.status === 'completed' && value.native === 'succeeded' && value.persistence === 'succeeded') { setDraft(null); setReview(null); } } }
    catch (err) { if (active.current) { setResult(uncertain(err)); setError(err); } }
    finally { writing.current = false; if (active.current) { setBusy(false); refresh(); } }
  }
  const refreshButton = <button className="btn btn-ghost btn-icon-only btn-small" aria-label="刷新 Plugin 和 Hook" title="刷新 Plugin 和 Hook" disabled={!running || busy || inventories.some((query) => query.isFetching)} onClick={refresh}><Icon name="refresh" size={14} className={inventories.some((query) => query.isFetching) ? 'spin' : undefined} /></button>;
  return <>
    <section className="card stack">
      <div className="section-head">
        <h3>Plugin</h3>
        <div className="row">
          <Link className="btn btn-ghost btn-small" to="/plugins">管理配置</Link>
          {refreshButton}
          <button className="btn btn-primary btn-small" disabled={locked || !installed.length} onClick={() => { setKeyword(''); setChoosing(true); }}><Icon name="plus" size={14} />安装</button>
        </div>
      </div>
      <SelectMenu ariaLabel="筛选已安装 Agent" value={filter} disabled={busy} options={[{ value: '', label: '全部 Agent' }, ...installed.map((agent) => ({ value: agent, label: labels[agent] }))]} onChange={setFilter} />
      <ErrorBanner error={inventories.find((query) => query.error)?.error ?? (!draft ? error : null)} />
      {!hookPlugin && !draft ? <Result value={result} /> : null}
      {!running ? <p className="muted">环境未运行</p> : loading ? <Loading /> : !installed.length ? <p className="muted">没有可配置的 Agent</p> : !rows.some(({ data }) => data.plugins.length) ? (
        <EmptyState icon="package"><strong>{inventories.some((query) => query.isError) ? '安装清单未确认' : '暂无 Plugin'}</strong></EmptyState>
      ) : <div className="table-scroll">
        <table className="table">
          <thead><tr><th>名称</th><th>Agent</th><th>实际安装版本</th><th>状态</th><th aria-label="操作" /></tr></thead>
          <tbody>{rows.flatMap(({ agent, data }) => data.plugins.map((plugin) => <tr key={`${agent}:${plugin.id}`}>
            <td><div className="resource-identity">
              <span className="resource-icon"><Icon name="package" size={18} /></span>
              <button className="config-name" onClick={() => setPluginDetail({ agent, id: plugin.id })}><span className="resource-name">{plugin.name}</span><span className="resource-meta mono">{plugin.source}</span></button>
            </div></td>
            <td><span className="badge">{labels[agent]}</span></td>
            <td>{plugin.version ? <span className="badge">{plugin.version}</span> : <span className="muted">—</span>}</td>
            <td><span className={`badge${plugin.enabled === true ? ' badge-ok' : plugin.enabled === undefined ? ' badge-warn' : ''}`}>{plugin.enabled === true ? <Icon name="check" size={12} className="status-icon" /> : null}{plugin.enabled === undefined ? '状态未知' : plugin.enabled ? '启用' : '停用'}</span></td>
            <td className="table-actions"><button className="btn btn-ghost btn-small" disabled={locked} onClick={() => setPluginDetail({ agent, id: plugin.id })}>管理</button></td>
          </tr>))}</tbody>
        </table>
      </div>}
    </section>
    <section className="card stack">
      <div className="section-head"><h3>Hook</h3>{refreshButton}</div>
      {!running ? <p className="muted">环境未运行</p> : loading ? <Loading /> : <>
        <ErrorBanner error={inventories.find((query) => query.error)?.error} />
        {hookGroups.length ? <div className="table-scroll">
          <table className="table">
            <thead><tr><th>Plugin</th><th>Agent</th><th>Hook</th><th aria-label="操作" /></tr></thead>
            <tbody>{hookGroups.map((group) => <tr key={`${group.agent}:${group.pluginId}`}>
              <td><div className="resource-identity">
                <span className="resource-icon"><Icon name="code" size={18} /></span>
                <button className="config-name" onClick={() => showHooks(group.agent, group.pluginId)}>
                  <span className="resource-name">{group.name}</span>
                  {group.name !== group.pluginId ? <span className="resource-meta">{group.pluginId}</span> : null}
                </button>
              </div></td>
              <td><span className="badge">{labels[group.agent]}</span></td>
              <td><span className="badge">{group.hooks.length} {group.agent === 'omp' ? '个入口' : '个 Hook'}</span></td>
              <td className="table-actions"><button className="btn btn-ghost btn-small" onClick={() => showHooks(group.agent, group.pluginId)}><Icon name="code" size={14} />查看</button></td>
            </tr>)}</tbody>
          </table>
        </div> : <EmptyState icon="code"><strong>{inventories.some((query) => query.isError) || rows.some(({ data }) => data.hookDiscovery === 'unknown') ? 'Hook 清单未确认' : '暂无 Hook'}</strong></EmptyState>}
        {rows.some(({ data }) => data.hookDiscovery === 'unknown') ? <div className="row">{rows.filter(({ data }) => data.hookDiscovery === 'unknown').map(({ agent, data }) => <span className="badge badge-warn" key={agent} title={data.reason}>{labels[agent]} · 清单未确认</span>)}</div> : null}
      </>}
    </section>
    {selectedHooks && !draft ? <Dialog title={`${selectedHooks.name} · Hook`} onDismiss={() => { if (!writing.current) { setHookPlugin(null); setResult(null); setError(null); } }} dismissDisabled={busy} wide>
      <div className="stack">
        <div className="row">
          <span className="badge">{labels[selectedHooks.agent]}</span>
          <span className="badge">{selectedHooks.hooks.length} {selectedHooks.agent === 'omp' ? '个入口' : '个 Hook'}</span>
          {selectedHooks.agent === 'omp' ? <span className="badge badge-warn" title="Hook 入口已发现，注册与执行状态未确认">注册 / 执行未知</span> : null}
        </div>
        {[...events].map(([event, handlers]) => <section className="settings-section" key={event}>
          <div className="section-head"><h3>{event === 'entry' ? 'Hook 入口' : event}</h3>{handlers.length > 1 ? <span className="badge">{handlers.length}</span> : null}</div>
          {handlers.map((hook) => {
            const managed = hook.isManaged || hook.trustStatus === 'managed';
            return <div className="card stack" key={hook.key}>
              {selectedHooks.agent === 'codex' ? <div className="section-head">
                <div className="row">
                  <span className={`badge${managed ? '' : hook.trustStatus === 'trusted' ? ' badge-ok' : ' badge-warn'}`}>
                    {hook.trustStatus === 'trusted' ? <Icon name="check" size={12} className="status-icon" /> : null}
                    {managed ? '受管理 · 只读' : hook.trustStatus === 'trusted' ? '已信任' : hook.trustStatus === 'modified' ? '内容已变化' : hook.trustStatus === 'untrusted' ? '待审阅' : hook.trustStatus}
                  </span>
                  {!managed && ['untrusted', 'modified'].includes(hook.trustStatus) ? <button className="btn btn-small" disabled={locked || !hook.currentHash} onClick={() => void inspect(selectedHooks.agent, hook)}>审阅并信任</button> : !managed && hook.trustStatus === 'trusted' ? <button className="btn btn-ghost btn-small" disabled={locked || !hook.currentHash} onClick={() => open(selectedHooks.agent, { action: 'untrust', key: hook.key, currentHash: hook.currentHash, confirmed: true })}>撤销信任</button> : null}
                </div>
                <ToggleSwitch label="启用" checked={hook.enabled === true} disabled={locked || !!managed || hook.trustStatus !== 'trusted' || hook.enabled === undefined || !hook.currentHash} onCheckedChange={(checked) => { void apply({ agent: selectedHooks.agent, request: { action: checked ? 'enable' : 'disable', key: hook.key, currentHash: hook.currentHash, confirmed: true } }); }} />
              </div> : null}
              <pre className="env-code-block">{hook.command ?? hook.sourcePath}</pre>
              {hook.command ? <details><summary>来源</summary><Field label="文件"><span className="mono">{hook.sourcePath}</span></Field></details> : null}
            </div>;
          })}
        </section>)}
        <ErrorBanner error={error} /><Result value={result} />
      </div>
    </Dialog> : null}
    {choosing ? <Dialog title="选择 Plugin" onDismiss={() => setChoosing(false)}>
      <div className="stack">
        <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索库中 Plugin" placeholder="搜索名称或 ID" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
        <ErrorBanner error={libraries.find((query) => query.error)?.error} />
        {libraries.some((query) => query.isPending) ? <Loading /> : <div className="selection-list">
          {libraries.flatMap((query) => query.data?.items ?? []).flatMap((source) => source.plugins.filter((plugin) => `${plugin.name} ${plugin.id}`.toLowerCase().includes(keyword.trim().toLowerCase())).map((plugin) => <button key={`${source.id}:${plugin.id}`} className="selection-option" onClick={() => { setApplying({ source, plugin }); setChoosing(false); }}>
            <span className="resource-identity"><span className="resource-icon"><Icon name="package" size={18} /></span><span className="selection-copy"><span className="resource-name">{plugin.name}</span><span className="resource-meta">{labels[source.agent]} · {source.name}</span></span></span>
            <span className="btn btn-primary btn-small">选择</span>
          </button>))}
        </div>}
        {libraries.every((query) => query.isSuccess && !query.data.items.some((source) => source.plugins.length)) ? <EmptyState icon="package"><strong>暂无 Plugin</strong></EmptyState> : null}
        <div className="dialog-actions"><button className="btn" onClick={() => setChoosing(false)}>取消</button></div>
      </div>
    </Dialog> : null}
    {applying ? <PluginApplyDialog source={applying.source} plugin={applying.plugin} worker={id} workerAgents={installed} onClose={() => setApplying(null)} onApplied={refresh} /> : null}
    {pluginDetail ? <PluginMaintenance key={`${pluginDetail.agent}:${pluginDetail.id}`} worker={id} initial={pluginDetail} inventories={allRows} onClose={() => setPluginDetail(null)} onApplied={refresh} /> : null}
    {draft ? <Dialog title={draft.request.action === 'trust' ? '审阅并信任 Hook' : '撤销 Hook 信任'} onDismiss={dismiss} dismissDisabled={busy} wide={draft.request.action === 'trust'}>
      <div className="stack">
        <div className="row"><span className="badge">{labels[draft.agent]}</span><span className="badge">新会话生效</span></div>
        {draft.request.action === 'trust' ? reviewing ? <Loading /> : review ? <>
          <div className="field-grid">
            <Field label="Plugin">{review.pluginId}</Field>
            <Field label="源内容">{review.contentComplete ? '完整' : '不完整'}</Field>
            <div className="span-2"><Field label="来源"><span className="mono">{review.sourcePath}</span></Field></div>
            <div className="span-2"><Field label="执行权限">Worker 用户权限 · 非沙箱 · 非平台安全认证</Field></div>
            <div className="span-2"><Field label="指纹范围">原生 key / currentHash · 不保证覆盖运行时产物</Field></div>
          </div>
          {review.command ? <Field label="命令"><pre className="env-code-block">{review.command}</pre></Field> : null}
          {review.files.map((file, index) => <details key={`${file.path}:${index}`} open><summary className="mono">{file.path}</summary><pre className="env-code-block">{file.content}</pre></details>)}
        </> : null : <>
          <Field label="对象">{selectedHooks?.name ?? draft.request.key}</Field>
        </>}
        <ErrorBanner error={error} /><Result value={result} />
        <div className="dialog-actions">
          <button className="btn" disabled={busy} onClick={dismiss}>{result ? '关闭' : '取消'}</button>
          <button className={draft.request.action === 'trust' ? 'btn btn-primary' : 'btn btn-danger'} disabled={locked || !!result || (draft.request.action === 'trust' && !review)} onClick={() => void apply()}>{busy ? '处理中…' : draft.request.action === 'trust' ? '确认信任' : '确认'}</button>
        </div>
      </div>
    </Dialog> : null}
  </>;
}

type PluginAction = 'plugin-enable' | 'plugin-disable' | 'update' | 'uninstall';
const actionLabels: Record<PluginAction, string> = { 'plugin-enable': '启用', 'plugin-disable': '停用', update: '更新插件', uninstall: '卸载' };
function PluginMaintenance({ worker, initial, inventories, onClose, onApplied }: { worker: string; initial: { agent: Agent; id: string }; inventories: { agent: Agent; data: NativePluginInventory }[]; onClose: () => void; onApplied: () => void }) {
  const [choices, setChoices] = useState<Partial<Record<Agent, string>>>({ [initial.agent]: initial.id });
  const [action, setAction] = useState<PluginAction | null>(null);
  const [results, setResults] = useState<Partial<Record<Agent, NativePluginResult>>>({});
  const [readbacks, setReadbacks] = useState(inventories);
  const [errors, setErrors] = useState<Partial<Record<Agent, unknown>>>({});
  const [busy, setBusy] = useState(false);
  const writing = useRef(false);
  const submitted = Object.keys(results).length > 0;
  const initialData = inventories.find((row) => row.agent === initial.agent)?.data;
  const initialMarket = initialData?.sources.find((source) => source.name === initialData.plugins.find((plugin) => plugin.id === initial.id)?.marketplace && source.configuredPlugins !== undefined);
  async function refresh() {
    for (const { agent } of inventories) {
      if (!choices[agent]) continue;
      try {
        const data = await listNativePlugins(worker, agent);
        setReadbacks((previous) => previous.map((row) => row.agent === agent ? { agent, data } : row));
        setErrors((previous) => ({ ...previous, [agent]: null }));
      } catch (error) { setErrors((previous) => ({ ...previous, [agent]: error })); }
    }
    onApplied();
  }
  async function apply() {
    if (!action || writing.current || submitted) return;
    writing.current = true; setBusy(true);
    for (const { agent } of inventories) {
      const target = choices[agent];
      if (!target) continue;
      let value: NativePluginResult;
      try { value = await applyNativePlugin(worker, agent, { action: action === 'update' && agent === 'codex' ? 'update-marketplace' : action, target, confirmed: true }); }
      catch (error) { value = uncertain(error); }
      setResults((previous) => ({ ...previous, [agent]: value }));
    }
    await refresh();
    writing.current = false; setBusy(false);
  }
  const updatingCodex = action === 'update' && initial.agent === 'codex';
  return <Dialog title={updatingCodex ? '更新市场' : action ? `${actionLabels[action]}${action === 'update' ? '' : ' Plugin'}` : 'Plugin 详情'} dismissDisabled={busy} onDismiss={() => { if (!writing.current) onClose(); }}>
    <div className="stack">
      {readbacks.map(({ agent, data }) => {
        const selected = choices[agent];
        const plugin = data.plugins.find((item) => item.id === selected);
        const updatingMarket = action === 'update' && agent === 'codex';
        const markets = data.sources.filter((source) => source.configuredPlugins !== undefined);
        const market = markets.find((source) => source.name === selected);
        const affected = inventories.find((row) => row.agent === agent)?.data.sources.find((source) => source.name === selected)?.configuredPlugins ?? [];
        return <section className="settings-section stack" key={agent}>
          <ToggleSwitch label={labels[agent]} checked={!!selected} disabled={busy || submitted || agent === initial.agent || !action || (updatingMarket ? markets.length === 0 : data.plugins.length === 0)} onCheckedChange={(checked) => setChoices((previous) => ({ ...previous, [agent]: checked ? updatingMarket ? markets[0]?.name : data.plugins[0]?.id : undefined }))} />
          {selected ? updatingMarket ? <>
            <label className="form-field"><span>市场</span><SelectMenu ariaLabel="Codex 更新市场" value={selected} disabled={busy || submitted} options={markets.map((source) => ({ value: source.name, label: source.name }))} onChange={(value) => setChoices((previous) => ({ ...previous, codex: value }))} /></label>
            <Field label="原生来源"><span className="mono">{market?.source || '—'}</span></Field>
            <div className="table-scroll"><table className="table">
              <thead><tr><th>受影响的已配置 Plugin</th><th>实际版本</th><th>插件状态</th></tr></thead>
              <tbody>{affected.map((id) => {
                const current = data.plugins.find((item) => item.id === id);
                return <tr key={id}><td className="mono">{id}</td><td>{current?.version || '未知'}</td><td>{current?.enabled === undefined ? '未知' : current.enabled ? '启用' : '停用'}</td></tr>;
              })}</tbody>
            </table></div>
            <Field label="生效">新会话</Field>
            <Result value={results[agent] ?? null} /><ErrorBanner error={errors[agent]} />
          </> : <>
            {agent !== initial.agent ? <SelectMenu ariaLabel={`${labels[agent]} 已安装 Plugin`} value={selected} disabled={busy || submitted} options={data.plugins.map((item) => ({ value: item.id, label: item.name }))} onChange={(value) => setChoices((previous) => ({ ...previous, [agent]: value }))} /> : null}
            <div className="field-grid">
              <Field label="Plugin ID">{selected}</Field><Field label="实际安装版本">{plugin?.version || (plugin ? '未知' : '未安装')}</Field>
              <div className="span-2"><Field label="原生来源"><span className="mono">{plugin?.source || '—'}</span></Field></div>
              <Field label="插件状态">{!plugin ? '未安装' : plugin.enabled === undefined ? '未知' : plugin.enabled ? '启用' : '停用'}</Field>
              <Field label="生效">新会话</Field>
              <Field label="登记">原生清单</Field><Field label="已发现 Hook">{data.hooks.filter((hook) => hook.pluginId === selected).length}</Field>
            </div>
            <Result value={results[agent] ?? null} /><ErrorBanner error={errors[agent]} />
          </> : null}
        </section>;
      })}
      <div className="dialog-actions">
        <button className="btn" disabled={busy} onClick={onClose}>{submitted ? '关闭' : '取消'}</button>
        {submitted ? <button className="btn" disabled={busy} onClick={() => void refresh()}>刷新原生状态</button> : action ? <button className={action === 'uninstall' ? 'btn btn-danger' : 'btn btn-primary'} disabled={busy} onClick={() => void apply()}>{busy ? '处理中…' : `确认${updatingCodex ? '更新市场' : actionLabels[action]}`}</button> : (['plugin-enable', 'plugin-disable', 'update', 'uninstall'] as const).map((value) => <button className={value === 'uninstall' ? 'btn btn-danger' : 'btn'} key={value} disabled={value === 'update' && initial.agent === 'codex' && !initialMarket} onClick={() => {
          if (value === 'update' && initial.agent === 'codex') setChoices((previous) => ({ ...previous, codex: initialMarket?.name }));
          setAction(value);
        }}>{value === 'update' && initial.agent === 'codex' ? '更新市场' : actionLabels[value]}</button>)}
      </div>
    </div>
  </Dialog>;
}
