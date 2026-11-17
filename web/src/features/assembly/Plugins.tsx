import { useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { useQueries, useQuery } from '@tanstack/react-query';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu } from '../../shared/ui';
import { listAllContainers } from '../environments/api';
import { addPluginSource, deletePluginEntry, listPluginSources } from './plugins-api';
import type { Agent, PluginEntry, PluginSource } from './plugins-api';
import { PluginApplyDialog, PluginPanel } from './PluginPanel';
import { ResourceWorkspace } from './ResourceLibrary'
import './config-pages.css';

export default function Plugins() {
  const [params, setParams] = useSearchParams();
  const agent = params.get('agent') === 'omp' ? 'omp' : params.get('agent') === 'codex' ? 'codex' : '';
  const sources = useQueries({ queries: (['codex', 'omp'] as const).map((value) => ({ queryKey: ['plugin-sources', value], queryFn: () => listPluginSources(value) })) });
  const environments = useQuery({ queryKey: ['containers', 'native-plugin-targets'], queryFn: listAllContainers });
  const [worker, setWorker] = useState('');
  const target = environments.data?.find((item) => item.id === worker);
  const [addingAgent, setAddingAgent] = useState<Agent>('codex');
  const [keyword, setKeyword] = useState('');
  const [adding, setAdding] = useState(false);
  const [url, setURL] = useState('');
  const [detail, setDetail] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [deleting, setDeleting] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [applying, setApplying] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const writing = useRef(false);
  const items = sources.flatMap((query) => query.data?.items ?? []);
  const loading = sources.some((query) => query.isPending);
  const fetching = sources.some((query) => query.isFetching);
  const sourceError = sources.find((query) => query.error)?.error;
  const needle = keyword.trim().toLowerCase();
  const rows = items.flatMap((source) => source.plugins.map((plugin) => ({ source, plugin })));
  const visible = rows.filter(({ source, plugin }) => (!agent || source.agent === agent) && `${source.name} ${plugin.name} ${plugin.id}`.toLowerCase().includes(needle));
  function add() { setError(null); setURL(''); setAdding(true); }
  async function mutate(action: () => Promise<unknown>) {
    if (writing.current) return;
    writing.current = true; setBusy(true); setError(null);
    try { await action(); setAdding(false); setDeleting(null); setDetail(null); await Promise.all(sources.map((query) => query.refetch())); }
    catch (err) { setError(err); }
    finally { writing.current = false; setBusy(false); }
  }
  return <ResourceWorkspace kind="plugin" actions={!worker ? <button className="btn btn-primary" onClick={add}><Icon name="plus" size={15} />添加 Plugin</button> : null}>
    <div className="toolbar">
      <SelectMenu ariaLabel="Plugin 环境" value={worker} disabled={busy} options={[{ value: '', label: '资源库' }, ...(environments.data ?? []).map((item) => ({ value: item.id, label: item.name }))]} onChange={setWorker} searchable />
      {!worker ? <>
        <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 Plugin" placeholder="搜索名称或 ID" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
        <SelectMenu ariaLabel="筛选 Agent" value={agent} disabled={busy} options={[{ value: '', label: '全部 Agent' }, { value: 'codex', label: 'Codex' }, { value: 'omp', label: 'OMP' }]} onChange={(value) => setParams((current) => { const next = new URLSearchParams(current); if (value) next.set('agent', value); else next.delete('agent'); return next; })} />
        <button className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新 Plugin 列表" title="刷新 Plugin 列表" disabled={fetching || busy} onClick={() => { sources.forEach((query) => { void query.refetch(); }); }}><Icon name="refresh" size={14} className={fetching ? 'spin' : undefined} /></button>
      </> : null}
    </div>
    <ErrorBanner error={environments.error} />
    {target ? <PluginPanel key={target.id} id={target.id} running={target.status === 'running'} agents={target.agents ?? []} /> : !worker ? <>
    <ErrorBanner error={sourceError ?? (!adding && !deleting ? error : null)} />
    {loading ? <Loading /> : sourceError && !items.length ? null : !visible.length ? (
      <EmptyState icon={needle ? 'search' : 'package'}>
        <strong>{needle ? '没有匹配的 Plugin' : '暂无 Plugin'}</strong>
        {!rows.length ? <p>集中管理 Codex 和 OMP 插件，按需应用到环境。</p> : null}
        {rows.length ? <button className="btn" onClick={() => { setKeyword(''); setParams((current) => { const next = new URLSearchParams(current); next.delete('agent'); return next; }); }}>清空筛选</button> : <button className="btn btn-primary" onClick={add}><Icon name="plus" />添加 Plugin</button>}
      </EmptyState>
    ) : <div className="table-scroll">
      <table className="table">
        <thead><tr><th>名称</th><th>Agent</th><th>来源</th><th>库快照版本</th><th>更新时间</th><th aria-label="操作" /></tr></thead>
        <tbody>{visible.map(({ source, plugin }) => <tr key={`${source.id}:${plugin.id}`}>
          <td><div className="resource-identity">
            <span className="resource-icon"><Icon name="package" size={18} /></span>
            <button className="config-name" onClick={() => setDetail({ source, plugin })}>
              <span className="resource-name">{plugin.name}</span>
              {plugin.id !== plugin.name ? <span className="resource-id mono">{plugin.id}</span> : null}
            </button>
          </div></td>
          <td><span className="badge">{source.agent === 'codex' ? 'Codex' : 'OMP'}</span></td>
          <td><span className="resource-meta">{source.name}</span></td>
          <td>{plugin.version ? <span className="badge">{plugin.version}</span> : <span className="muted">—</span>}</td>
          <td className="resource-meta">{new Date(source.updatedAt).toLocaleString()}</td>
          <td className="table-actions"><div className="row">
            <button className="btn btn-ghost btn-small" onClick={() => setApplying({ source, plugin })}><Icon name="upload" size={14} />应用</button>
            <button className="btn btn-ghost btn-small config-danger" aria-label={`删除 ${plugin.name}`} onClick={() => { setError(null); setDeleting({ source, plugin }); }}><Icon name="trash" size={14} />删除</button>
          </div></td>
        </tr>)}</tbody>
      </table>
    </div>}
    </> : null}
    {adding ? <Dialog title="添加 Plugin" onDismiss={() => { if (!writing.current) setAdding(false); }} dismissDisabled={busy}>
      <form className="stack" onSubmit={(event) => { event.preventDefault(); void mutate(() => addPluginSource(addingAgent, url.trim())); }}>
        <label className="form-field"><span>Agent</span><SelectMenu ariaLabel="Plugin 格式" value={addingAgent} disabled={busy} options={[{ value: 'codex', label: 'Codex' }, { value: 'omp', label: 'OMP' }]} onChange={(value) => { if (value === 'codex' || value === 'omp') setAddingAgent(value); }} /></label>
        <label className="form-field"><span>{addingAgent === 'omp' ? '公开来源：GitHub / npm spec / HTTPS JSON 市场' : '公开 GitHub 市场仓库'}</span><input required type="text" placeholder={addingAgent === 'omp' ? 'npm:package@1.0.0 或 https://example.com/marketplace.json' : 'https://github.com/owner/repository.git'} value={url} disabled={busy} onChange={(event) => setURL(event.target.value)} /></label>
        {addingAgent === 'omp' ? <p className="muted">同一 npm 包重新登记 spec 会更新当前私人定义，但不会自动更新环境或既有公共版本。市场里的 npm 条目不受 OMP 支持；npm 使用独立安装。</p> : <p className="muted">npm 插件经原生市场条目安装；不支持 Codex 裸 npm 入口。</p>}
        <ErrorBanner error={error} />
        <div className="dialog-actions"><button type="button" className="btn" disabled={busy} onClick={() => setAdding(false)}>取消</button><button className="btn btn-primary" disabled={busy || !url.trim()}>{busy ? '保存中…' : '添加'}</button></div>
      </form>
    </Dialog> : null}
    {detail ? <Dialog title={detail.plugin.name} onDismiss={() => { if (!writing.current) setDetail(null); }} dismissDisabled={busy}>
      <div className="stack">
        <div className="row"><span className="badge">{detail.source.agent === 'codex' ? 'Codex' : 'OMP'}</span></div>
        {detail.plugin.description ? <p className="muted">{detail.plugin.description}</p> : null}
        <div className="field-grid">
          <Field label="库快照版本">{detail.plugin.version || '—'}</Field>
          <Field label="来源">{detail.source.name}</Field>
          <Field label="更新时间">{new Date(detail.source.updatedAt).toLocaleString()}</Field>
          {detail.plugin.id !== detail.plugin.name ? <div className="span-2"><Field label="Plugin ID"><span className="mono">{detail.plugin.id}</span></Field></div> : null}
          <div className="span-2"><Field label="目录传输"><span className="mono">{detail.source.kind ?? 'git'} · {detail.source.url}</span></Field></div>
          {detail.plugin.source ? <div className="span-2"><Field label="插件本体来源"><pre className="skill-file-text">{JSON.stringify(detail.plugin.source, null, 2)}</pre></Field></div> : null}
          {detail.source.commit ? <div className="span-2"><Field label="发现时 Commit"><span className="mono">{detail.source.commit}</span></Field></div> : null}
        </div>
        <ErrorBanner error={error} />
        <div className="dialog-actions">
          <button className="btn btn-ghost" disabled={busy} onClick={() => void mutate(() => addPluginSource(detail.source.agent, detail.source.kind === 'npm' && typeof detail.plugin.source === 'object' && detail.plugin.source.version ? `${detail.source.url}@${detail.plugin.source.version}` : detail.source.url))}><Icon name="refresh" size={14} />刷新库快照</button>
          <button className="btn" disabled={busy} onClick={() => setDetail(null)}>关闭</button>
          <button className="btn btn-primary" disabled={busy} onClick={() => { setApplying(detail); setDetail(null); }}><Icon name="plus" size={14} />应用</button>
        </div>
      </div>
    </Dialog> : null}
    {deleting ? <Dialog title="删除 Plugin" onDismiss={() => { if (!writing.current) setDeleting(null); }} dismissDisabled={busy}>
      <div className="stack">
        <div className="field-grid"><Field label="名称">{deleting.plugin.name}</Field><Field label="范围">配置库 · {deleting.source.agent === 'codex' ? 'Codex' : 'OMP'}</Field></div>
        <ErrorBanner error={error} />
        <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={() => void mutate(() => deletePluginEntry(deleting.source, deleting.plugin))}><Icon name="trash" size={14} />{busy ? '删除中…' : '删除'}</button></div>
      </div>
    </Dialog> : null}
    {applying ? <PluginApplyDialog source={applying.source} plugin={applying.plugin} onClose={() => setApplying(null)} /> : null}
  </ResourceWorkspace>;
}
