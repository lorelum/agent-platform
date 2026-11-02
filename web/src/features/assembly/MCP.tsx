import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { Dialog, ErrorBanner, SelectMenu, useUnsavedChanges } from '../../shared/ui';
import { listMCPSources } from './mcp-api';

type Source = Schemas['MCPSource'];
type Pair = { key: string; value: string };
function Values({ label, value, onChange }: { label: string; value: Pair[]; onChange: (value: Pair[]) => void }) {
  return <div className="form-field"><span>{label}</span>{value.map((pair, index) => <div className="row" key={index}>
    <input aria-label={`${label}名称 ${index + 1}`} value={pair.key} autoComplete="off" onChange={(event) => onChange(value.map((entry, i) => i === index ? { ...entry, key: event.target.value } : entry))} />
    <input type="password" aria-label={`${label}值 ${index + 1}`} value={pair.value} autoComplete="new-password" onChange={(event) => onChange(value.map((entry, i) => i === index ? { ...entry, value: event.target.value } : entry))} />
    <button type="button" className="btn btn-small" onClick={() => onChange(value.filter((_, i) => i !== index))}>移除</button>
  </div>)}<button type="button" className="btn btn-small" onClick={() => onChange([...value, { key: '', value: '' }])}>添加{label}</button></div>;
}
export default function MCP() {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  const [editing, setEditing] = useState<Source | null>(null);
  const [env, setEnv] = useState<Pair[]>([]);
  const [headers, setHeaders] = useState<Pair[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [deleting, setDeleting] = useState<Source | null>(null);
  const guard = useUnsavedChanges(dirty && !busy);
  function edit(source: Source) {
    setEditing({ ...source, args: [...(source.args ?? [])] });
    setEnv(Object.entries(source.env ?? {}).map(([key, value]) => ({ key, value })));
    setHeaders(Object.entries(source.headers ?? {}).map(([key, value]) => ({ key, value })));
    setError(null); setDirty(false);
  }
  async function save() {
    if (!editing || busy) return;
    const pairs = editing.transport === 'stdio' ? env : headers;
    if (pairs.some((pair, index) => !pair.key || pairs.slice(0, index).some((previous) => editing.transport === 'http' ? previous.key.toLowerCase() === pair.key.toLowerCase() : previous.key === pair.key))) { setError(new Error('名称不能为空或重复。')); return; }
    setBusy(true); setError(null);
    const value: Source = editing.transport === 'stdio'
      ? { id: editing.id, revision: editing.revision, name: editing.name, enabled: editing.enabled, transport: 'stdio', command: editing.command, args: editing.args, cwd: editing.cwd, env: Object.fromEntries(env.map((pair) => [pair.key, pair.value])) }
      : { id: editing.id, revision: editing.revision, name: editing.name, enabled: editing.enabled, transport: 'http', url: editing.url, headers: Object.fromEntries(headers.map((pair) => [pair.key, pair.value])) };
    try {
      await readJson(await authedFetch(editing.id ? `/v1/mcp-sources/${editing.id}` : '/v1/mcp-sources', { method: editing.id ? 'PUT' : 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(value) }));
      setEditing(null); setEnv([]); setHeaders([]); setDirty(false); await sources.refetch();
    } catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <div className="page page-narrow">{guard}<div className="page-head"><h2>MCP</h2><button className="btn btn-primary" disabled={busy || !!editing} onClick={() => edit({ name: '', enabled: true, transport: 'stdio', command: '', args: [] })}>新建来源</button></div>
    <ErrorBanner error={error ?? sources.error} />
    <section className="card"><table className="table"><thead><tr><th>名称</th><th>连接</th><th>状态</th><th>操作</th></tr></thead><tbody>{sources.data?.items.map((source) => <tr key={source.id}><td>{source.name}</td><td>{source.transport}</td><td>{source.enabled ? '启用' : '停用'} · v{source.revision}</td><td><div className="row"><button className="btn btn-small" disabled={busy || !!editing} onClick={() => edit(source)}>编辑</button><button className="btn btn-small" disabled={busy || !!editing} onClick={() => setDeleting(source)}>删除</button></div></td></tr>)}</tbody></table></section>
    {editing ? <form className="card stack" onSubmit={(event) => { event.preventDefault(); void save(); }} onChange={() => setDirty(true)}>
      <h3>{editing.id ? editing.name : '新建 MCP'}</h3>
      <label className="form-field"><span>名称</span><input required maxLength={256} value={editing.name} onChange={(event) => setEditing({ ...editing, name: event.target.value })} /></label>
      <label className="row"><input type="checkbox" checked={editing.enabled} onChange={(event) => setEditing({ ...editing, enabled: event.target.checked })} />启用</label>
      <SelectMenu ariaLabel="MCP 连接方式" value={editing.transport} onChange={(value) => { if (value === 'stdio' || value === 'http') { setEditing({ ...editing, transport: value }); setDirty(true); } }} options={[{ value: 'stdio', label: 'stdio' }, { value: 'http', label: 'Streamable HTTP' }]} />
      {editing.transport === 'stdio' ? <>
        <label className="form-field"><span>命令</span><input required value={editing.command ?? ''} autoComplete="off" onChange={(event) => setEditing({ ...editing, command: event.target.value })} /></label>
        <div className="form-field"><span>参数</span>{(editing.args ?? []).map((arg, index) => <div className="row" key={index}><input aria-label={`参数 ${index + 1}`} value={arg} onChange={(event) => setEditing({ ...editing, args: editing.args?.map((item, i) => i === index ? event.target.value : item) })} /><button type="button" className="btn btn-small" onClick={() => { setEditing({ ...editing, args: editing.args?.filter((_, i) => i !== index) }); setDirty(true); }}>移除</button></div>)}<button type="button" className="btn btn-small" onClick={() => { setEditing({ ...editing, args: [...(editing.args ?? []), ''] }); setDirty(true); }}>添加参数</button></div>
        <label className="form-field"><span>工作目录</span><input value={editing.cwd ?? ''} autoComplete="off" onChange={(event) => setEditing({ ...editing, cwd: event.target.value })} /></label>
        <Values label="环境变量" value={env} onChange={(value) => { setEnv(value); setDirty(true); }} />
      </> : <><label className="form-field"><span>URL</span><input type="url" required value={editing.url ?? ''} autoComplete="off" onChange={(event) => setEditing({ ...editing, url: event.target.value })} /></label><Values label="请求头" value={headers} onChange={(value) => { setHeaders(value); setDirty(true); }} /></>}
      <div className="row"><button className="btn btn-primary" disabled={busy}>保存</button><button type="button" className="btn" disabled={busy} onClick={() => { setEditing(null); setEnv([]); setHeaders([]); setDirty(false); }}>取消</button></div>
    </form> : null}
    {deleting ? <Dialog title="删除 MCP 来源" onDismiss={() => setDeleting(null)} dismissDisabled={busy}><div className="stack"><p>{deleting.name}</p><div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={async () => { setBusy(true); setError(null); try { const response = await authedFetch(`/v1/mcp-sources/${deleting.id}?revision=${deleting.revision}`, { method: 'DELETE' }); if (!response.ok) await readJson(response); setDeleting(null); await sources.refetch(); } catch (err) { setError(err); } finally { setBusy(false); } }}>确认删除</button></div></div></Dialog> : null}
  </div>;
}
