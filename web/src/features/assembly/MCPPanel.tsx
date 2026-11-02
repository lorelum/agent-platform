import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, ErrorBanner, Icon, SelectMenu } from '../../shared/ui';
import { listMCPSources } from './mcp-api';
import { NativeResults } from './SkillsPanel';

type Agent = 'codex' | 'omp';
export function InitialMCP({ agents, value, onChange }: { agents: Agent[]; value: Schemas['MCPSelection'][]; onChange: (value: Schemas['MCPSelection'][]) => void }) {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  return <div className="form-field"><span>首次 MCP</span><ErrorBanner error={sources.error} />{sources.data?.items.filter((source) => source.enabled).map((source) => <div key={source.id} className="row"><span>{source.name}</span>{agents.map((agent) => <label className="row" key={agent}><input type="checkbox" checked={value.some((selection) => selection.sourceId === source.id && selection.agents.includes(agent))} onChange={(event) => {
    if (!source.id) return;
    const previous = value.find((selection) => selection.sourceId === source.id)?.agents ?? [];
    const next = event.target.checked ? [...previous, agent] : previous.filter((item) => item !== agent);
    onChange([...value.filter((selection) => selection.sourceId !== source.id), ...(next.length ? [{ sourceId: source.id, agents: next }] : [])]);
  }} />{agent}</label>)}</div>)}</div>;
}
export function MCPPanel({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  const state = useQuery({ queryKey: ['worker-mcp', id], queryFn: async () => readJson<Schemas['MCPState']>(await authedFetch(`/v1/containers/${id}/mcp`)), refetchInterval: (query) => ['accepted', 'dispatched'].includes(query.state.data?.operation.status ?? '') ? 2000 : false });
  const [target, setTarget] = useState('');
  const [selected, setSelected] = useState<string[]>([]);
  const [preview, setPreview] = useState<Schemas['MCPPreview'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const operation = state.data?.revision ? state.data.operation : null;
  const selectedAgents: Agent[] = target === 'both' ? ['codex', 'omp'] : target === 'codex' || target === 'omp' ? [target] : [];
  async function prepare(reload: boolean) {
    setBusy(true); setError(null);
    try { setPreview(await readJson<Schemas['MCPPreview']>(await authedFetch(`/v1/containers/${id}/mcp/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agents: selectedAgents, sourceIds: selected, reload }) }))); }
    catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <section className="card stack"><div className="section-head"><h3>MCP</h3><button className="btn btn-ghost btn-small" disabled={busy || state.isFetching} onClick={() => void state.refetch()}><Icon name="refresh" size={14} className={state.isFetching ? 'spin' : undefined} /> 刷新状态</button></div>
    {state.data?.revision ? <div className="stack">{Object.entries(state.data.snapshot.agents).map(([agent, entries]) => <div className="row" key={agent}><strong>{agent}</strong>{entries.map((entry) => <span className="badge" key={entry.id}>{entry.name} · v{entry.revision} · {entry.enabled ? '启用' : '停用'}</span>)}</div>)}</div> : null}
    <SelectMenu ariaLabel="MCP 目标 Agent" value={target} onChange={(value) => { setTarget(value); setSelected([]); }} placeholder="选择 Agent" options={[...(['codex', 'omp'] as const).filter((agent) => agents.includes(agent)).map((agent) => ({ value: agent, label: agent })), ...(agents.includes('codex') && agents.includes('omp') ? [{ value: 'both', label: 'Codex + OMP' }] : [])]} />
    <div className="stack">{sources.data?.items.map((source) => <label className="row" key={source.id}><input type="checkbox" disabled={busy || !target} checked={!!source.id && selected.includes(source.id)} onChange={(event) => { if (!source.id) return; setSelected(event.target.checked ? [...selected, source.id] : selected.filter((value) => value !== source.id)); }} />{source.name} · {source.enabled ? '启用' : '停用'}</label>)}</div>
    <div className="row"><button className="btn" disabled={!running || !target || busy} onClick={() => void prepare(false)}>只应用</button><button className="btn btn-primary" disabled={!running || !target || busy} onClick={() => void prepare(true)}>应用并 Reload</button></div>
    <ErrorBanner error={error ?? state.error ?? sources.error} />{uncertain ? <p role="status">操作结果未知</p> : null}
    {operation ? <details open className="skill-results"><summary>{operation.id} · {operation.status}</summary><div className="stack">{Object.entries(operation.delivery).map(([agent, status]) => <div key={agent}>{agent} 配置交付 · {status}</div>)}<div>连接 · {operation.connection}　工具注册 · {operation.registration}　实际采用 · {operation.adoption}</div>{operation.reason ? <div>{operation.reason}</div> : null}{operation.reload ? <NativeResults value={operation.native} /> : <div>未主动 Reload</div>}</div></details> : null}
    {preview ? <Dialog title={preview.sourceIds.length ? '确认替换 MCP' : '确认清除平台 MCP'} onDismiss={() => setPreview(null)} dismissDisabled={busy}><div className="stack"><p>{preview.agents.join(' + ')}</p>{preview.sources.map((source) => <div key={source.id}>{source.name} · v{source.revision} · {source.enabled ? '启用' : '停用'}</div>)}{preview.reload ? <p>将中断并重载 {preview.agents.join(' / ')} 的未归档顶层会话，不自动续跑。</p> : null}<div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={async () => {
      setBusy(true); setError(null); setUncertain(false);
      try { await readJson(await authedFetch(`/v1/containers/${id}/mcp`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agents: preview.agents, sourceIds: preview.sourceIds, reload: preview.reload, confirmation: preview.confirmation }) })); }
      catch (err) { setError(err); setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500)); }
      finally { setBusy(false); setPreview(null); await state.refetch(); }
    }}>确认应用{preview.reload ? '并 Reload' : ''}</button></div></div></Dialog> : null}
  </section>;
}
