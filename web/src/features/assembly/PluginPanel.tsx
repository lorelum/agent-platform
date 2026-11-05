import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQueries, useQuery } from '@tanstack/react-query';
import { ApiError } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu, ToggleSwitch } from '../../shared/ui';
import { listAllContainers } from '../environments/api';
import { applyNativePlugin, installLibraryPlugin, listNativePlugins, listPluginSources, reviewNativeHook } from './plugins-api';
import type { Agent, NativeHookReview, NativePluginInventory, NativePluginRequest, NativePluginResult, PluginEntry, PluginSource } from './plugins-api';
import './config-pages.css';
import './plugins.css';

const labels = { codex: 'Codex', omp: 'OMP' };
const resultLabels = { completed: '已完成', partial: '原生操作完成 · 持久化未知', unknown: '结果未知', failed: '失败' };
function uncertain(error: unknown): NativePluginResult {
  const rejected = error instanceof ApiError && error.status >= 400 && error.status < 500 && error.status !== 408;
  return { status: rejected ? 'failed' : 'unknown', native: rejected ? 'failed' : 'unknown', persistence: 'unknown', reason: rejected ? error.message : '请求结果未确认', effect: 'new-session' };
}
function Result({ value }: { value: NativePluginResult | null }) {
  return value && value.status !== 'completed' ? <p role="status" className="muted">{resultLabels[value.status]} · 新会话生效{value.reason ? ` · ${value.reason}` : ''}</p> : null;
}

export function PluginApplyDialog({ source, plugin, worker, onClose, onApplied, onSuccess }: { source: PluginSource; plugin: PluginEntry; worker?: string; onClose: () => void; onApplied?: () => void; onSuccess?: () => void }) {
  const environments = useQuery({ queryKey: ['containers', 'native-plugin-targets'], queryFn: listAllContainers, enabled: !worker });
  const [selected, setSelected] = useState(worker ?? '');
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<NativePluginResult | null>(null);
  const [error, setError] = useState<unknown>(null);
  const writing = useRef(false);
  const active = useRef(true);
  useEffect(() => { active.current = true; return () => { active.current = false; }; }, []);
  const targets = (environments.data ?? []).filter((item) => item.status === 'running' && item.agents?.includes(source.agent));
  const target = worker ?? targets.find((item) => item.id === selected)?.id;
  async function apply() {
    if (writing.current || !target || result) return;
    writing.current = true; setBusy(true); setError(null);
    try {
      const value = await installLibraryPlugin(target, source, plugin);
      if (active.current) {
        setResult(value); onApplied?.();
        if (value.status === 'completed' && value.native === 'succeeded' && value.persistence === 'succeeded') { onSuccess?.(); onClose(); }
      }
    }
    catch (err) { if (active.current) { setError(err); setResult(uncertain(err)); onApplied?.(); } }
    finally { writing.current = false; if (active.current) setBusy(false); }
  }
  return <Dialog title={`应用 Plugin · ${plugin.name}`} onDismiss={() => { if (!writing.current) onClose(); }} dismissDisabled={busy}><div className="stack">
    {worker ? <span>{labels[source.agent]} · {worker}</span> : <label className="form-field">目标环境<SelectMenu ariaLabel="选择目标环境" value={selected} onChange={setSelected} disabled={busy || !!result} placeholder="选择环境" searchable options={targets.map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}` }))} /></label>}
    {!worker ? <><ErrorBanner error={environments.error} />{environments.isPending ? <Loading /> : !targets.length ? <span className="muted">暂无运行中且已安装 {labels[source.agent]} 的环境</span> : null}</> : null}
    <span className="mono">{plugin.id}</span><span className="mono">{source.url}</span>
    <dl className="plugin-facts"><dt>权限</dt><dd>第三方原生代码 · Worker 用户权限 · 非沙箱</dd><dt>Hook</dt><dd>{source.agent === 'omp' ? '无逐 Hook 信任控制' : '原生审阅与信任'}</dd><dt>生效</dt><dd>新会话</dd></dl>
    <ErrorBanner error={error} /><div className="dialog-actions"><button className="btn" disabled={busy} onClick={onClose}>{result ? '关闭' : '取消'}</button><button className="btn btn-primary operation-feedback" data-state={busy ? 'checking' : !result ? 'idle' : result.status === 'failed' ? 'failed' : 'unknown'} aria-live="polite" aria-busy={busy} title={result ? `${result.reason ?? resultLabels[result.status]} · 新会话生效；不会自动重试` : undefined} disabled={busy || !target || !!result} onClick={() => void apply()}>{busy ? '应用中…' : !result ? '确认应用' : result.status === 'failed' ? '应用失败' : result.status === 'partial' ? '持久化未知' : '结果未知'}</button></div>
  </div></Dialog>;
}

type Draft = { agent: Agent; request: NativePluginRequest };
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
  const [applied, setApplied] = useState(false);
  useEffect(() => {
    if (!applied) return;
    const timer = window.setTimeout(() => setApplied(false), 2000);
    return () => window.clearTimeout(timer);
  }, [applied]);
  const [draft, setDraft] = useState<Draft | null>(null);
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
  const rows = inventories.flatMap((query, index) => query.data ? [{ agent: installed[index], data: query.data }] : []);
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
  function open(agent: Agent, request: NativePluginRequest) { setError(null); setResult(null); setReview(null); setDraft({ agent, request }); }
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
  const refreshButton = <button className="btn btn-ghost btn-icon-only btn-small" aria-label="刷新 Plugin 和 Hook" title="刷新 Plugin 和 Hook" disabled={!running || busy || inventories.some((query) => query.isFetching)} onClick={refresh}><Icon name="refresh" size={14} /></button>;
  return <>
    <section className="card stack"><div className="section-head"><h3>Plugin</h3><div className="row"><Link className="btn btn-ghost btn-small" to="/plugins">管理配置</Link>{refreshButton}<button className="btn btn-primary btn-small operation-feedback" data-state={applied ? 'succeeded' : 'idle'} aria-live="polite" disabled={locked || !installed.length} onClick={() => { setApplied(false); setKeyword(''); setChoosing(true); }}><Icon name={applied ? 'check' : 'plus'} size={14} />{applied ? '应用成功' : '应用'}</button></div></div>
      <ErrorBanner error={inventories.find((query) => query.error)?.error ?? (!draft ? error : null)} /><Result value={result} />
      {!running ? <p className="muted">环境未运行</p> : loading ? <Loading /> : !installed.length ? <p className="muted">没有可配置的 Agent</p> : <div className="table-scroll"><table className="table"><thead><tr><th>名称</th><th>Agent</th><th>版本</th><th>状态</th><th aria-label="操作" /></tr></thead><tbody>{rows.flatMap(({ agent, data }) => data.plugins.map((plugin) => <tr key={`${agent}:${plugin.id}`}><td><span className="resource-name">{plugin.name}</span><div className="resource-meta mono">{plugin.source}</div></td><td><span className="badge">{labels[agent]}</span></td><td>{plugin.version ?? '—'}</td><td>{plugin.enabled === undefined ? '启用状态未知' : plugin.enabled ? '启用' : '停用'}</td><td className="table-actions"><button className="btn btn-ghost btn-small config-danger" aria-label={`删除 Plugin ${plugin.name}`} title="从当前环境卸载，不删除配置库来源" disabled={locked} onClick={() => open(agent, { action: 'uninstall', target: plugin.id, confirmed: true })}><Icon name="trash" size={14} />删除</button></td></tr>))}</tbody></table>{rows.length && !rows.some(({ data }) => data.plugins.length) ? <EmptyState icon="layers"><strong>暂无已安装 Plugin</strong></EmptyState> : null}</div>}
    </section>
    <section className="card stack"><div className="section-head"><h3>Hook</h3>{refreshButton}</div>{!running ? <p className="muted">环境未运行</p> : loading ? <Loading /> : <><ErrorBanner error={inventories.find((query) => query.error)?.error} /><div className="table-scroll"><table className="table"><thead><tr><th>Plugin</th><th>Agent</th><th>Hook</th></tr></thead><tbody>{hookGroups.map((group) => <tr key={`${group.agent}:${group.pluginId}`}><td><button className="config-name" onClick={() => { setError(null); setResult(null); setHookPlugin({ agent: group.agent, pluginId: group.pluginId }); }}><span className="resource-name">{group.name}</span>{group.name !== group.pluginId ? <span className="resource-meta">{group.pluginId}</span> : null}</button></td><td><span className="badge">{labels[group.agent]}</span></td><td>{group.hooks.length} {group.agent === 'omp' ? '个入口' : '个 Hook'}</td></tr>)}</tbody></table></div>{rows.map(({ agent, data }) => <div key={agent}>{data.hookDiscovery === 'unknown' ? <span className="muted">{labels[agent]} · Hook 清单未知{data.reason ? ` · ${data.reason}` : ''}</span> : !data.hooks.length ? <span className="muted">{labels[agent]} · 暂无 Hook</span> : null}</div>)}</>}
    </section>
    {selectedHooks && !draft ? <Dialog title={`${selectedHooks.name} · Hook`} onDismiss={() => { if (!writing.current) { setHookPlugin(null); setResult(null); setError(null); } }} dismissDisabled={busy} wide><div className="stack">
      <div className="row"><span className="badge">{labels[selectedHooks.agent]}</span><span className="muted">{selectedHooks.pluginId}{selectedHooks.agent === 'omp' ? ' · Hook 入口 · 注册 / 执行未知' : ''}</span></div>
      {[...events].map(([event, handlers]) => <section className="stack" key={event}><h4>{event === 'entry' ? 'Hook 入口' : event}</h4>{handlers.map((hook) => {
        const managed = hook.isManaged || hook.trustStatus === 'managed';
        return <div className="stack" key={hook.key}>
          <div className="section-head"><code>{hook.command ?? hook.sourcePath}</code>{selectedHooks.agent === 'codex' ? <ToggleSwitch label="启用" checked={!!managed || (hook.enabled === true && hook.trustStatus === 'trusted')} disabled={locked || !!managed || hook.trustStatus !== 'trusted' || hook.enabled === undefined || !hook.currentHash} onCheckedChange={(checked) => { void apply({ agent: selectedHooks.agent, request: { action: checked ? 'enable' : 'disable', key: hook.key, currentHash: hook.currentHash, confirmed: true } }); }} /> : null}</div>
          {selectedHooks.agent === 'codex' ? <div className="row"><span className="muted">{managed ? '受管理 · 只读' : hook.trustStatus === 'trusted' ? '已信任' : hook.trustStatus === 'modified' ? '内容已变化' : hook.trustStatus === 'untrusted' ? '待审阅' : hook.trustStatus}</span>{!managed && ['untrusted', 'modified'].includes(hook.trustStatus) ? <button className="btn btn-small" disabled={locked || !hook.currentHash} onClick={() => void inspect(selectedHooks.agent, hook)}>审阅并信任</button> : !managed && hook.trustStatus === 'trusted' ? <button className="btn btn-ghost btn-small" disabled={locked || !hook.currentHash} onClick={() => open(selectedHooks.agent, { action: 'untrust', key: hook.key, currentHash: hook.currentHash, confirmed: true })}>撤销信任</button> : null}</div> : null}
        </div>;
      })}</section>)}
      <ErrorBanner error={error} /><Result value={result} />
    </div></Dialog> : null}
    {choosing ? <Dialog title="选择 Plugin" onDismiss={() => setChoosing(false)}><div className="stack"><label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索库中 Plugin" placeholder="搜索名称或 ID" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label><ErrorBanner error={libraries.find((query) => query.error)?.error} />{libraries.some((query) => query.isPending) ? <Loading /> : <div className="selection-list">{libraries.flatMap((query) => query.data?.items ?? []).flatMap((source) => source.plugins.filter((plugin) => `${plugin.name} ${plugin.id}`.toLowerCase().includes(keyword.trim().toLowerCase())).map((plugin) => <button key={`${source.id}:${plugin.id}`} className="selection-option" onClick={() => { setApplying({ source, plugin }); setChoosing(false); }}><span className="selection-copy"><span className="resource-name">{plugin.name}</span><span className="resource-meta">{labels[source.agent]} · {source.name}</span></span><span className="btn btn-primary btn-small">选择</span></button>))}</div>}{libraries.every((query) => query.isSuccess && !query.data.items.some((source) => source.plugins.length)) ? <p className="muted">暂无 Plugin</p> : null}<div className="dialog-actions"><button className="btn" onClick={() => setChoosing(false)}>取消</button></div></div></Dialog> : null}
    {applying ? <PluginApplyDialog source={applying.source} plugin={applying.plugin} worker={id} onClose={() => setApplying(null)} onApplied={refresh} onSuccess={() => setApplied(true)} /> : null}
    {draft ? <Dialog title={draft.request.action === 'uninstall' ? '卸载 Plugin' : draft.request.action === 'trust' ? '审阅并信任 Hook' : '撤销 Hook 信任'} onDismiss={dismiss} dismissDisabled={busy} wide={draft.request.action === 'trust'}><div className="stack"><span className="badge">{labels[draft.agent]}</span>{draft.request.target ? <span>{draft.request.target}</span> : null}{draft.request.action === 'trust' ? reviewing ? <Loading /> : review ? <><dl className="plugin-facts"><dt>Plugin</dt><dd>{review.pluginId}</dd><dt>来源</dt><dd className="mono">{review.sourcePath}</dd><dt>命令</dt><dd className="mono">{review.command ?? '—'}</dd><dt>源内容</dt><dd>{review.contentComplete ? '完整' : '不完整'}</dd><dt>执行权限</dt><dd>Worker 用户权限 · 非沙箱 · 非平台安全认证</dd><dt>指纹范围</dt><dd>原生 key / currentHash；不保证覆盖运行时产物</dd></dl>{review.files.map((file, index) => <details key={`${file.path}:${index}`} open><summary className="mono">{file.path}</summary><pre className="plugin-source mono">{file.content}</pre></details>)}</> : null : <p>确认{draft.request.action === 'uninstall' ? '原生卸载此 Plugin' : '撤销此 Hook 的原生信任'}？新会话生效。</p>}<ErrorBanner error={error} /><Result value={result} /><div className="dialog-actions"><button className="btn" disabled={busy} onClick={dismiss}>{result ? '关闭' : '取消'}</button><button className={draft.request.action === 'trust' ? 'btn btn-primary' : 'btn btn-danger'} disabled={locked || !!result || (draft.request.action === 'trust' && !review)} onClick={() => void apply()}>{busy ? '处理中…' : draft.request.action === 'trust' ? '确认信任' : '确认'}</button></div></div></Dialog> : null}
  </>;
}
