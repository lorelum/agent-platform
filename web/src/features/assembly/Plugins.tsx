import { useEffect, useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading } from '../../shared/ui';
import { addPluginSource, deletePluginSource, listPluginSources } from './plugins-api';
import type { Agent, PluginEntry, PluginSource } from './plugins-api';
import { PluginApplyDialog } from './PluginPanel';
import './config-pages.css';
import './plugins.css';

export default function Plugins() {
  const [params, setParams] = useSearchParams();
  const agent: Agent = params.get('agent') === 'omp' ? 'omp' : 'codex';
  return <PluginLibrary key={agent} agent={agent} onAgent={(value) => setParams({ agent: value })} />;
}

function PluginLibrary({ agent, onAgent }: { agent: Agent; onAgent: (value: Agent) => void }) {
  const sources = useQuery({ queryKey: ['plugin-sources', agent], queryFn: () => listPluginSources(agent) });
  const [keyword, setKeyword] = useState('');
  const [adding, setAdding] = useState(false);
  const [url, setURL] = useState('');
  const [detail, setDetail] = useState<{ source: PluginSource; plugin?: PluginEntry } | null>(null);
  const [deleting, setDeleting] = useState<{ source: PluginSource; plugin?: PluginEntry } | null>(null);
  const [applying, setApplying] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [applied, setApplied] = useState<string | null>(null);
  useEffect(() => {
    if (!applied) return;
    const timer = window.setTimeout(() => setApplied(null), 2000);
    return () => window.clearTimeout(timer);
  }, [applied]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const writing = useRef(false);
  const items = sources.data?.items ?? [];
  const needle = keyword.trim().toLowerCase();
  const rows = items.flatMap<{ source: PluginSource; plugin?: PluginEntry }>((source) => source.plugins.length ? source.plugins.map((plugin) => ({ source, plugin })) : [{ source }]);
  const visible = rows.filter(({ source, plugin }) => `${source.name} ${plugin?.name ?? ''} ${plugin?.id ?? ''}`.toLowerCase().includes(needle));
  function add() { setError(null); setURL(''); setAdding(true); }
  async function mutate(action: () => Promise<unknown>) {
    if (writing.current) return;
    writing.current = true; setBusy(true); setError(null);
    try { await action(); setAdding(false); setDeleting(null); setDetail(null); await sources.refetch(); }
    catch (err) { setError(err); }
    finally { writing.current = false; setBusy(false); }
  }
  return <div className="page">
    <div className="page-head"><h2>Plugin</h2>{items.length || !sources.isSuccess ? <button className="btn btn-primary" onClick={add}><Icon name="plus" size={15} />添加来源</button> : null}</div>
    <nav className="config-tabs" aria-label="Plugin">{(['codex', 'omp'] as const).map((value) => <button key={value} className={`config-tab${agent === value ? ' active' : ''}`} aria-current={agent === value ? 'page' : undefined} disabled={busy} onClick={() => onAgent(value)}>{value === 'codex' ? 'Codex' : 'OMP'}</button>)}</nav>
    <div className="toolbar"><label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 Plugin" placeholder="搜索名称或 ID" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label><button className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新 Plugin" title="刷新 Plugin" disabled={sources.isFetching || busy} onClick={() => void sources.refetch()}><Icon name="refresh" size={14} className={sources.isFetching ? 'spin' : undefined} /></button></div>
    <ErrorBanner error={sources.error ?? (!adding && !deleting ? error : null)} />
    {sources.isPending ? <Loading /> : sources.isError && !sources.data ? null : !visible.length ? <EmptyState icon={needle ? 'search' : 'layers'}><strong>{needle ? '没有匹配的 Plugin' : '暂无 Plugin'}</strong>{items.length ? <button className="btn" onClick={() => setKeyword('')}>清空搜索</button> : <button className="btn btn-primary" onClick={add}><Icon name="plus" />添加来源</button>}</EmptyState> : <div className="table-scroll"><table className="table"><thead><tr><th>名称</th><th>来源</th><th>版本</th><th>更新时间</th><th aria-label="操作" /></tr></thead><tbody>{visible.map(({ source, plugin }) => <tr key={`${source.id}:${plugin?.id ?? ''}`}><td><button className="config-name" onClick={() => setDetail({ source, plugin })}><span className="resource-name">{plugin?.name ?? source.name}</span><span className="resource-id mono">{plugin?.id ?? '无 Plugin 条目'}</span></button></td><td><button className="config-name" onClick={() => setDetail({ source })}>{source.name}</button></td><td>{plugin?.version ?? '—'}</td><td className="muted">{new Date(source.updatedAt).toLocaleString()}</td><td className="table-actions"><div className="row">{plugin ? <button className="btn btn-ghost btn-small operation-feedback" data-state={applied === `${source.id}:${plugin.id}` ? 'succeeded' : 'idle'} aria-live="polite" onClick={() => { setApplied(null); setApplying({ source, plugin }); }}><Icon name={applied === `${source.id}:${plugin.id}` ? 'check' : 'upload'} size={14} />{applied === `${source.id}:${plugin.id}` ? '应用成功' : '应用'}</button> : null}<button className="btn btn-ghost btn-small config-danger" onClick={() => { setError(null); setDeleting({ source, plugin }); }}><Icon name="trash" size={14} />删除</button></div></td></tr>)}</tbody></table></div>}
    {adding ? <Dialog title="添加 Plugin 来源" onDismiss={() => { if (!writing.current) setAdding(false); }} dismissDisabled={busy}><form className="stack" onSubmit={(event) => { event.preventDefault(); void mutate(() => addPluginSource(agent, url.trim())); }}><label className="form-field">公开 GitHub Git URL<input required type="url" placeholder="https://github.com/owner/repository.git" value={url} disabled={busy} onChange={(event) => setURL(event.target.value)} /></label><ErrorBanner error={error} /><div className="dialog-actions"><button type="button" className="btn" disabled={busy} onClick={() => setAdding(false)}>取消</button><button className="btn btn-primary" disabled={busy || !url.trim()}>{busy ? '保存中…' : '添加'}</button></div></form></Dialog> : null}
    {detail ? <Dialog title={detail.plugin?.name ?? detail.source.name} onDismiss={() => setDetail(null)}><div className="stack">{detail.plugin?.description ? <p>{detail.plugin.description}</p> : null}<dl className="plugin-facts"><dt>来源</dt><dd>{detail.source.name}</dd><dt>Git URL</dt><dd className="mono">{detail.source.url}</dd><dt>Commit</dt><dd className="mono">{detail.source.commit}</dd>{detail.plugin ? <><dt>Plugin</dt><dd className="mono">{detail.plugin.id}</dd><dt>版本</dt><dd>{detail.plugin.version ?? '—'}</dd></> : null}</dl><div className="dialog-actions"><button className="btn btn-danger" onClick={() => { setError(null); setDeleting({ source: detail.source }); setDetail(null); }}>删除来源</button><button className="btn" onClick={() => setDetail(null)}>关闭</button></div></div></Dialog> : null}
    {deleting ? <Dialog title={deleting.plugin ? '删除 Plugin 条目' : '删除 Plugin 来源'} onDismiss={() => { if (!writing.current) setDeleting(null); }} dismissDisabled={busy}><div className="stack"><p>确定删除「{deleting.plugin?.name ?? deleting.source.name}」？</p><ErrorBanner error={error} /><div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={() => void mutate(() => deletePluginSource(deleting.source, deleting.plugin))}>删除</button></div></div></Dialog> : null}
    {applying ? <PluginApplyDialog source={applying.source} plugin={applying.plugin} onClose={() => setApplying(null)} onSuccess={() => setApplied(`${applying.source.id}:${applying.plugin.id}`)} /> : null}
  </div>;
}
