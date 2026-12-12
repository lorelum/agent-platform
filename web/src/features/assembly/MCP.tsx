import { useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu, useEditorDismiss } from '../../shared/ui';
import { listMCPSources } from './mcp-api';
import { injectionTargets } from '../../api/containers';
import { Link } from 'react-router-dom';
import { MCPPanel } from './MCPPanel';
import { PublicCopyUpdate, PublicResult, ResourceWorkspace } from './ResourceLibrary';
import { MCPAgentChoices, MCPSourceDialog, mcpAgents, type MCPAgent, type ValuePair } from './ResourceDialogs';
import { useOperationStatus } from './useInjectionProgress';
import './config-pages.css';

type Source = Schemas['MCPSource'];

export default function MCP() {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  const environments = useQuery(injectionTargets);
  const [worker, setWorker] = useState('');
  const target = environments.data?.find((item) => item.id === worker);
  const [keyword, setKeyword] = useState('');
  const [editing, setEditing] = useState<Source | null>(null);
  const [env, setEnv] = useState<ValuePair[]>([]);
  const [headers, setHeaders] = useState<ValuePair[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [deleting, setDeleting] = useState<Source | null>(null);
  const [applying, setApplying] = useState<Source | null>(null);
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
    const seen = new Map<string, number>();
    for (const [index, pair] of pairs.entries()) {
      const key = editing.transport === 'http' ? pair.key.toLowerCase() : pair.key;
      const prior = seen.get(key);
      if (key && prior === undefined) { seen.set(key, index); continue; }
      const label = editing.transport === 'http' ? '请求头' : '环境变量';
      setError(new Error(prior === undefined ? `第 ${index + 1} 行${label}名称为空。` : `第 ${index + 1} 行${label}名称与第 ${prior + 1} 行重复。`));
      event.currentTarget.querySelector<HTMLInputElement>(`input[aria-label="${label}名称 ${index + 1}"]`)?.focus();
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

  const createAction = <button type="button" className="btn btn-primary" onClick={create}><Icon name="plus" size={15} />新建 MCP</button>;
  return (
    <ResourceWorkspace kind="mcp" actions={!worker && items.length ? createAction : null}>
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
          {!items.length ? createAction : <button type="button" className="btn" onClick={() => setKeyword('')}>清空搜索</button>}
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
                      {source.id && source.publicCopy ? <PublicCopyUpdate kind="mcp" id={source.id} name={source.name} /> : null}
                      <button type="button" className="btn btn-ghost btn-small" onClick={() => setApplying(source)}><Icon name="upload" size={14} />应用</button>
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
      </> : null}
      {editing ? <MCPSourceDialog source={editing} env={env} headers={headers} onChange={(value) => { setEditing(value); setDirty(true); }} onEnvChange={(value) => { setEnv(value); setDirty(true); }} onHeadersChange={(value) => { setHeaders(value); setDirty(true); }} onSubmit={save} onClose={dismiss} busy={busy} error={error} protection={protection} /> : null}
      {applying?.id ? <ApplyMCPDialog sourceId={applying.id} name={applying.name} enabled={applying.enabled} environments={environments.data ?? []} onClose={() => setApplying(null)} /> : null}
      {deleting ? (
        <Dialog title="删除 MCP" onDismiss={() => setDeleting(null)} dismissDisabled={busy}>
          <div className="stack">
            <div className="field-grid"><span className="resource-name">{deleting.name}</span><span className="badge">资源库</span></div>
            <p className="muted">只删除资源库配置，不清除已应用到环境的配置。</p>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button>
              <button type="button" className="btn btn-danger" disabled={busy} onClick={() => void remove()}>{busy ? '删除中…' : '确认删除'}</button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </ResourceWorkspace>
  );
}

function ApplyMCPDialog({ sourceId, name, enabled, environments, onClose }: {
  sourceId: string;
  name: string;
  enabled: boolean;
  environments: Schemas['ContainerSummary'][];
  onClose: () => void;
}) {
  const [worker, setWorker] = useState('');
  const [checked, setChecked] = useState<MCPAgent[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [receipt, setReceipt] = useState<{ value: Schemas['PublicApplyResult']; startedAt: number } | null>(null);
  const targets = environments.filter((item) => item.status === 'running' && item.agents?.some((value) => value === 'codex' || value === 'omp'));
  const agents = mcpAgents.filter((value) => targets.find((item) => item.id === worker)?.agents?.includes(value));
  const selected = agents.length === 1 ? agents : agents.filter((value) => checked.includes(value));
  const outcome = useOperationStatus(worker, 'mcp', receipt?.value ?? null, receipt?.startedAt ?? 0);

  async function apply() {
    if (!selected.length || busy || receipt) return;
    setBusy(true);
    setError(null);
    const path = `/v1/containers/${encodeURIComponent(worker)}/mcp`;
    const request = { agents: selected, sourceIds: [], upsertSourceId: sourceId, reload: true };
    const post = (body: object) => ({ method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    let submitting = false;
    try {
      const { confirmation } = await readJson<Schemas['MCPPreview']>(await authedFetch(`${path}/preview`, post(request)));
      submitting = true;
      const value = await readJson<Schemas['MCPOperation']>(await authedFetch(path, post({ ...request, confirmation })));
      setReceipt({ value, startedAt: Date.now() });
    } catch (err) {
      setError(err);
      if (submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408)) {
        setReceipt({ value: { status: 'unknown', reason: '提交结果未确认，请先查看环境状态' }, startedAt: Date.now() });
      }
    } finally {
      setBusy(false);
    }
  }

  return <Dialog title={`应用 MCP · ${name}`} onDismiss={onClose} dismissDisabled={busy}>
    <div className="stack">
      {outcome ? <PublicResult result={outcome} /> : <>
        <label className="form-field"><span>目标环境</span><SelectMenu ariaLabel="MCP 应用目标环境" value={worker} onChange={(value) => { setWorker(value); setChecked([]); setError(null); }} disabled={busy || !targets.length} searchable placeholder={targets.length ? '选择运行中的环境' : '暂无可用环境'} options={targets.map((item) => ({ value: item.id, label: item.name }))} /></label>
        <MCPAgentChoices agents={agents} selected={selected} onChange={(value) => { setChecked(value); setError(null); }} disabled={busy} />
        {!enabled ? <p className="muted">将写入停用配置，不会启用此 MCP。</p> : null}
      </>}
      <ErrorBanner error={error} />
      <div className="dialog-actions">
        <button type="button" className="btn" onClick={onClose} disabled={busy}>{outcome ? '关闭' : '取消'}</button>
        {outcome ? <><Link className="btn" to={`/environments/${encodeURIComponent(worker)}?tab=resources&resource=mcp`}>查看环境</Link>{outcome.status === 'unknown' && receipt?.value.id && ['accepted', 'dispatched'].includes(receipt.value.status) ? <button type="button" className="btn" onClick={() => setReceipt({ ...receipt, startedAt: Date.now() })}>回读本次操作</button> : null}</> : <button type="button" className="btn btn-primary" disabled={busy || !selected.length} onClick={() => void apply()}><Icon name="upload" size={14} />{busy ? '提交中…' : '确认应用'}</button>}
      </div>
    </div>
  </Dialog>;
}
