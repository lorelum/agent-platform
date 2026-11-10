import { useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu, ToggleSwitch, useEditorDismiss } from '../../shared/ui';
import { listMCPSources } from './mcp-api';
import { listAllContainers } from '../environments/api';
import { MCPPanel } from './MCPPanel';
import './config-pages.css';

type Source = Schemas['MCPSource'];
type Pair = { key: string; value: string };

function Values({ label, value, onChange }: { label: string; value: Pair[]; onChange: (value: Pair[]) => void }) {
  return (
    <div className="form-field">
      <div className="section-head">
        <span>{label}</span>
        <button type="button" className="btn btn-ghost btn-small" onClick={() => onChange([...value, { key: '', value: '' }])}>
          <Icon name="plus" size={14} /> 添加{label}
        </button>
      </div>
      {value.map((pair, index) => (
        <div className="config-field-row" key={index}>
          <div className="form-row">
            <input required className="mono" aria-label={`${label}名称 ${index + 1}`} value={pair.key} autoComplete="off" onChange={(event) => onChange(value.map((entry, i) => i === index ? { ...entry, key: event.target.value } : entry))} />
            <input type="password" aria-label={`${label}值 ${index + 1}`} value={pair.value} autoComplete="new-password" onChange={(event) => onChange(value.map((entry, i) => i === index ? { ...entry, value: event.target.value } : entry))} />
          </div>
          <button type="button" className="btn btn-ghost btn-icon-only btn-small config-danger" aria-label={`删除${label} ${index + 1}`} title={`删除${label} ${index + 1}`} onClick={() => onChange(value.filter((_, i) => i !== index))}>
            <Icon name="trash" size={14} />
          </button>
        </div>
      ))}
    </div>
  );
}

export default function MCP() {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  const environments = useQuery({ queryKey: ['containers', 'native-plugin-targets'], queryFn: listAllContainers });
  const [worker, setWorker] = useState('');
  const target = environments.data?.find((item) => item.id === worker);
  const [keyword, setKeyword] = useState('');
  const [editing, setEditing] = useState<Source | null>(null);
  const [env, setEnv] = useState<Pair[]>([]);
  const [headers, setHeaders] = useState<Pair[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [deleting, setDeleting] = useState<Source | null>(null);
  const { dismiss, protection } = useEditorDismiss(dirty, busy, () => {
    setEditing(null);
    setEnv([]);
    setHeaders([]);
    setDirty(false);
    setError(null);
  });
  const items = sources.data?.items ?? [];
  const needle = keyword.trim().toLowerCase();
  const visible = items.filter((source) => `${source.name} ${source.id}`.toLowerCase().includes(needle));

  function edit(source: Source) {
    setEditing({ ...source, args: [...(source.args ?? [])] });
    setEnv(Object.entries(source.env ?? {}).map(([key, value]) => ({ key, value })));
    setHeaders(Object.entries(source.headers ?? {}).map(([key, value]) => ({ key, value })));
    setError(null);
    setDirty(false);
  }

  function create() {
    edit({ name: '', enabled: true, transport: 'stdio', command: '', args: [] });
  }

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!editing || busy) return;
    const pairs = editing.transport === 'stdio' ? env : headers;
    if (pairs.some((pair, index) => !pair.key || pairs.slice(0, index).some((previous) => editing.transport === 'http' ? previous.key.toLowerCase() === pair.key.toLowerCase() : previous.key === pair.key))) {
      setError(new Error('名称不能为空或重复。'));
      return;
    }
    setBusy(true);
    setError(null);
    const value: Source = editing.transport === 'stdio'
      ? { id: editing.id, revision: editing.revision, name: editing.name, enabled: editing.enabled, transport: 'stdio', command: editing.command, args: editing.args, cwd: editing.cwd, env: Object.fromEntries(env.map((pair) => [pair.key, pair.value])) }
      : { id: editing.id, revision: editing.revision, name: editing.name, enabled: editing.enabled, transport: 'http', url: editing.url, headers: Object.fromEntries(headers.map((pair) => [pair.key, pair.value])) };
    try {
      await readJson(await authedFetch(editing.id ? `/v1/mcp-sources/${editing.id}` : '/v1/mcp-sources', {
        method: editing.id ? 'PUT' : 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(value),
      }));
      setEditing(null);
      setEnv([]);
      setHeaders([]);
      setDirty(false);
      await sources.refetch();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function remove() {
    if (!deleting || busy) return;
    setBusy(true);
    setError(null);
    try {
      const response = await authedFetch(`/v1/mcp-sources/${deleting.id}?revision=${deleting.revision}`, { method: 'DELETE' });
      if (!response.ok) await readJson(response);
      setDeleting(null);
      await sources.refetch();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="page">
      <div className="page-head">
        <h2>MCP</h2>
        {!worker && items.length > 0 ? (
          <button type="button" className="btn btn-primary" onClick={create}>
            <Icon name="plus" size={15} /> 新建 MCP
          </button>
        ) : null}
      </div>
      <div className="toolbar">
        <SelectMenu ariaLabel="MCP 环境" value={worker} disabled={busy} searchable options={[{ value: '', label: '资源库' }, ...(environments.data ?? []).map((item) => ({ value: item.id, label: item.name }))]} onChange={setWorker} />
        {!worker ? <>
        <label className="search-field">
          <Icon name="search" size={15} />
          <input value={keyword} onChange={(event) => setKeyword(event.target.value)} placeholder="搜索名称或 ID" aria-label="搜索 MCP" />
        </label>
        <button type="button" className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新 MCP" title="刷新 MCP" disabled={sources.isFetching} onClick={() => void sources.refetch()}>
          <Icon name="refresh" size={14} className={sources.isFetching ? 'spin' : undefined} />
        </button>
        </> : null}
      </div>
      <ErrorBanner error={environments.error} />
      {target ? <MCPPanel key={target.id} id={target.id} running={target.status === 'running'} agents={target.agents ?? []} /> : !worker ? <>
      <ErrorBanner error={sources.error} />
      {sources.isPending ? (
        <Loading />
      ) : sources.isError && !sources.data ? null : visible.length === 0 ? (
        <EmptyState icon={items.length === 0 ? 'mcp' : 'search'}>
          <strong>{items.length === 0 ? '暂无 MCP' : '没有匹配的 MCP'}</strong>
          {items.length === 0 ? <p>集中管理 MCP 连接配置，按需应用到环境。</p> : null}
          {items.length === 0 ? (
            <button type="button" className="btn btn-primary" onClick={create}><Icon name="plus" size={15} /> 新建 MCP</button>
          ) : (
            <button type="button" className="btn" onClick={() => setKeyword('')}>清空搜索</button>
          )}
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead><tr><th>名称</th><th>连接方式</th><th>状态</th><th>版本</th><th aria-label="操作" /></tr></thead>
            <tbody>
              {visible.map((source) => (
                <tr key={source.id}>
                  <td>
                    <button type="button" className="config-name" onClick={() => edit(source)}>
                      <span className="resource-name">{source.name}</span>
                      <span className="resource-id mono">{source.id}</span>
                    </button>
                  </td>
                  <td><span className="badge">{source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'}</span></td>
                  <td className={source.enabled ? undefined : 'muted'}>{source.enabled ? '启用' : '停用'}</td>
                  <td className="mono">v{source.revision}</td>
                  <td className="table-actions">
                    <div className="row">
                      <button type="button" className="btn btn-ghost btn-small" onClick={() => edit(source)}><Icon name="edit" size={14} /> 编辑</button>
                      <button type="button" className="btn btn-ghost btn-small config-danger" aria-label={`删除 MCP ${source.name}`} onClick={() => { setError(null); setDeleting(source); }}><Icon name="trash" size={14} /> 删除</button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {visible.length > 0 ? <p className="list-summary">本页 {visible.length} 个 MCP{needle ? ` · 共 ${items.length} 个` : ''}</p> : null}
      </> : null}
      {editing ? (
        <Dialog title={editing.id ? '编辑 MCP' : '新建 MCP'} onDismiss={dismiss} dismissDisabled={busy} wide>
          {protection}
          <form className="stack" onSubmit={save} onChange={() => setDirty(true)}>
            <fieldset className="form-fields" disabled={busy}>
              <div className="form-row">
                <label className="form-field">
                  <span>名称</span>
                  <input required maxLength={256} value={editing.name} onChange={(event) => setEditing({ ...editing, name: event.target.value })} />
                </label>
                <div className="form-field">
                  <span>连接方式</span>
                  <SelectMenu ariaLabel="MCP 连接方式" popupClassName="choice-picker" value={editing.transport} disabled={busy} options={[{ value: 'stdio', label: 'stdio' }, { value: 'http', label: 'Streamable HTTP' }]} onChange={(value) => {
                    if (value === 'stdio' || value === 'http') { setEditing({ ...editing, transport: value }); setDirty(true); }
                  }} />
                </div>
              </div>
              <ToggleSwitch label="启用" checked={editing.enabled} disabled={busy} onCheckedChange={(checked) => { setEditing({ ...editing, enabled: checked }); setDirty(true); }} />
              {editing.transport === 'stdio' ? (
                <>
                  <label className="form-field"><span>命令</span><input required className="mono" value={editing.command ?? ''} autoComplete="off" onChange={(event) => setEditing({ ...editing, command: event.target.value })} /></label>
                  <div className="form-field">
                    <div className="section-head">
                      <span>参数</span>
                      <button type="button" className="btn btn-ghost btn-small" onClick={() => { setEditing({ ...editing, args: [...(editing.args ?? []), ''] }); setDirty(true); }}><Icon name="plus" size={14} /> 添加参数</button>
                    </div>
                    {editing.args?.map((arg, index) => (
                      <div className="config-field-row" key={index}>
                        <input className="mono" aria-label={`参数 ${index + 1}`} value={arg} onChange={(event) => setEditing({ ...editing, args: editing.args?.map((item, i) => i === index ? event.target.value : item) })} />
                        <button type="button" className="btn btn-ghost btn-icon-only btn-small config-danger" aria-label={`删除参数 ${index + 1}`} title={`删除参数 ${index + 1}`} onClick={() => { setEditing({ ...editing, args: editing.args?.filter((_, i) => i !== index) }); setDirty(true); }}><Icon name="trash" size={14} /></button>
                      </div>
                    ))}
                  </div>
                  <Values label="环境变量" value={env} onChange={(value) => { setEnv(value); setDirty(true); }} />
                  <details className="env-advanced-config">
                    <summary>可选设置</summary>
                    <label className="form-field"><span>工作目录</span><input className="mono" value={editing.cwd ?? ''} autoComplete="off" onChange={(event) => setEditing({ ...editing, cwd: event.target.value })} /></label>
                  </details>
                </>
              ) : (
                <>
                  <label className="form-field"><span>URL</span><input type="url" required className="mono" value={editing.url ?? ''} autoComplete="off" onChange={(event) => setEditing({ ...editing, url: event.target.value })} /></label>
                  <Values label="请求头" value={headers} onChange={(value) => { setHeaders(value); setDirty(true); }} />
                </>
              )}
            </fieldset>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={dismiss}>取消</button>
              <button type="submit" className="btn btn-primary" disabled={busy || !editing.name.trim()}>{busy ? '保存中…' : '保存'}</button>
            </div>
          </form>
        </Dialog>
      ) : null}
      {deleting ? (
        <Dialog title="删除 MCP" onDismiss={() => setDeleting(null)} dismissDisabled={busy}>
          <div className="stack">
            <div className="field-grid"><span className="resource-name">{deleting.name}</span><span className="badge">资源库</span></div>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button>
              <button type="button" className="btn btn-danger" disabled={busy} onClick={() => void remove()}>{busy ? '删除中…' : '确认删除'}</button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </div>
  );
}
