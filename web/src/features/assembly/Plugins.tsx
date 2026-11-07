import { useEffect, useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, Loading } from '../../shared/ui';
import { addPluginSource, deletePluginEntry, listPluginSources } from './plugins-api';
import type { Agent, PluginEntry, PluginSource } from './plugins-api';
import { PluginApplyDialog } from './PluginPanel';
import './config-pages.css';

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
  const [detail, setDetail] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [deleting, setDeleting] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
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
  const rows = items.flatMap((source) => source.plugins.map((plugin) => ({ source, plugin })));
  const visible = rows.filter(({ source, plugin }) => `${source.name} ${plugin.name} ${plugin.id}`.toLowerCase().includes(needle));
  function add() { setError(null); setURL(''); setAdding(true); }
  async function mutate(action: () => Promise<unknown>) {
    if (writing.current) return;
    writing.current = true; setBusy(true); setError(null);
    try { await action(); setAdding(false); setDeleting(null); setDetail(null); await sources.refetch(); }
    catch (err) { setError(err); }
    finally { writing.current = false; setBusy(false); }
  }
  return <div className="page">
    <div className="page-head">
      <h2>Plugin</h2>
      {rows.length || !sources.isSuccess ? <button className="btn btn-primary" onClick={add}><Icon name="plus" size={15} />添加 Plugin</button> : null}
    </div>
    <nav className="config-tabs" aria-label="Plugin">
      {(['codex', 'omp'] as const).map((value) => <button key={value} className={`config-tab${agent === value ? ' active' : ''}`} aria-current={agent === value ? 'page' : undefined} disabled={busy} onClick={() => onAgent(value)}>{value === 'codex' ? 'Codex' : 'OMP'}</button>)}
    </nav>
    <div className="toolbar">
      <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 Plugin" placeholder="搜索名称或 ID" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
      <button className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新 Plugin" title="刷新 Plugin" disabled={sources.isFetching || busy} onClick={() => void sources.refetch()}><Icon name="refresh" size={14} className={sources.isFetching ? 'spin' : undefined} /></button>
    </div>
    <ErrorBanner error={sources.error ?? (!adding && !deleting ? error : null)} />
    {sources.isPending ? <Loading /> : sources.isError && !sources.data ? null : !visible.length ? (
      <EmptyState icon={needle ? 'search' : 'package'}>
        <strong>{needle ? '没有匹配的 Plugin' : '暂无 Plugin'}</strong>
        {rows.length ? <button className="btn" onClick={() => setKeyword('')}>清空搜索</button> : <button className="btn btn-primary" onClick={add}><Icon name="plus" />添加 Plugin</button>}
      </EmptyState>
    ) : <div className="table-scroll">
      <table className="table">
        <thead><tr><th>名称</th><th>来源</th><th>版本</th><th>更新时间</th><th aria-label="操作" /></tr></thead>
        <tbody>{visible.map(({ source, plugin }) => <tr key={`${source.id}:${plugin.id}`}>
          <td><div className="resource-identity">
            <span className="resource-icon"><Icon name="package" size={18} /></span>
            <button className="config-name" onClick={() => setDetail({ source, plugin })}>
              <span className="resource-name">{plugin.name}</span>
              {plugin.id !== plugin.name ? <span className="resource-id mono">{plugin.id}</span> : null}
            </button>
          </div></td>
          <td><span className="resource-meta">{source.name}</span></td>
          <td>{plugin.version ? <span className="badge">{plugin.version}</span> : <span className="muted">—</span>}</td>
          <td className="resource-meta">{new Date(source.updatedAt).toLocaleString()}</td>
          <td className="table-actions"><div className="row">
            <button className="btn btn-ghost btn-small operation-feedback" data-state={applied === `${source.id}:${plugin.id}` ? 'succeeded' : 'idle'} aria-live="polite" onClick={() => { setApplied(null); setApplying({ source, plugin }); }}><Icon name={applied === `${source.id}:${plugin.id}` ? 'check' : 'upload'} size={14} />{applied === `${source.id}:${plugin.id}` ? '应用成功' : '应用'}</button>
            <button className="btn btn-ghost btn-small config-danger" aria-label={`删除 ${plugin.name}`} onClick={() => { setError(null); setDeleting({ source, plugin }); }}><Icon name="trash" size={14} />删除</button>
          </div></td>
        </tr>)}</tbody>
      </table>
    </div>}
    {adding ? <Dialog title="添加 Plugin" onDismiss={() => { if (!writing.current) setAdding(false); }} dismissDisabled={busy}>
      <form className="stack" onSubmit={(event) => { event.preventDefault(); void mutate(() => addPluginSource(agent, url.trim())); }}>
        <div className="row"><span className="badge">{agent === 'codex' ? 'Codex' : 'OMP'}</span></div>
        <label className="form-field"><span>公开 GitHub 仓库</span><input required type="url" placeholder="https://github.com/owner/repository.git" value={url} disabled={busy} onChange={(event) => setURL(event.target.value)} /></label>
        <p className="muted">重复添加同一仓库会重新读取清单，更新 Plugin 条目并恢复已删除的条目。</p>
        <ErrorBanner error={error} />
        <div className="dialog-actions"><button type="button" className="btn" disabled={busy} onClick={() => setAdding(false)}>取消</button><button className="btn btn-primary" disabled={busy || !url.trim()}>{busy ? '保存中…' : '添加'}</button></div>
      </form>
    </Dialog> : null}
    {detail ? <Dialog title={detail.plugin.name} onDismiss={() => setDetail(null)}>
      <div className="stack">
        <div className="row"><span className="badge">{detail.source.agent === 'codex' ? 'Codex' : 'OMP'}</span>{detail.plugin.version ? <span className="badge">{detail.plugin.version}</span> : null}</div>
        {detail.plugin.description ? <p className="muted">{detail.plugin.description}</p> : null}
        <div className="field-grid">
          <Field label="来源">{detail.source.name}</Field>
          <Field label="更新时间">{new Date(detail.source.updatedAt).toLocaleString()}</Field>
          {detail.plugin.id !== detail.plugin.name ? <div className="span-2"><Field label="Plugin ID"><span className="mono">{detail.plugin.id}</span></Field></div> : null}
          <div className="span-2"><Field label="Git URL"><span className="mono">{detail.source.url}</span></Field></div>
          <div className="span-2"><Field label="Commit"><span className="mono">{detail.source.commit}</span></Field></div>
        </div>
        <div className="dialog-actions">
          <button className="btn btn-ghost config-danger" onClick={() => { setError(null); setDeleting(detail); setDetail(null); }}><Icon name="trash" size={14} />删除 Plugin</button>
          <button className="btn" onClick={() => setDetail(null)}>关闭</button>
        </div>
      </div>
    </Dialog> : null}
    {deleting ? <Dialog title="删除 Plugin" onDismiss={() => { if (!writing.current) setDeleting(null); }} dismissDisabled={busy}>
      <div className="stack">
        <div className="field-grid"><Field label="名称">{deleting.plugin.name}</Field><Field label="范围">配置库 · {deleting.source.agent === 'codex' ? 'Codex' : 'OMP'}</Field></div>
        <p>确定从配置库删除此 Plugin？已安装到环境的插件不受影响。</p>
        <ErrorBanner error={error} />
        <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={() => void mutate(() => deletePluginEntry(deleting.source, deleting.plugin))}><Icon name="trash" size={14} />{busy ? '删除中…' : '删除'}</button></div>
      </div>
    </Dialog> : null}
    {applying ? <PluginApplyDialog source={applying.source} plugin={applying.plugin} onClose={() => setApplying(null)} onSuccess={() => setApplied(`${applying.source.id}:${applying.plugin.id}`)} /> : null}
  </div>;
}
