import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu, StatusBadge } from '../../shared/ui';
import { listMCPSources } from './mcp-api';
import { assemblyReloadSummary } from './AssemblyReload';
import './config-pages.css';

type Agent = 'codex' | 'omp';
type Target = Agent | 'both';
type Draft = { target: Target; changes: Record<string, boolean> };
const AGENT_LABELS: Record<Agent, string> = { codex: 'Codex', omp: 'OMP' };
const isPublicMCP = (id?: string) => id?.startsWith('public-') === true;
const nativeSourceLabel = (entry: Schemas['MCPNativeEntry']) =>
  entry.source === 'platform' ? (isPublicMCP(entry.name) ? '团队共享' : '平台管理') : '非托管';

export function MCPPanel({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  const state = useQuery({
    queryKey: ['worker-mcp', id],
    queryFn: async ({ signal }) => readJson<Schemas['MCPState']>(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/mcp`, { signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) })),
    refetchInterval: (query) => !query.state.error && ['accepted', 'dispatched'].includes(query.state.data?.operation.status ?? '') ? 2000 : false,
  });
  const native = useQuery({
    queryKey: ['worker-mcp-native', id],
    queryFn: async ({ signal }) => readJson<Schemas['MCPNativeState']>(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/mcp/native`, { signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) })),
    enabled: running,
    refetchOnWindowFocus: false,
  });
  const [detail, setDetail] = useState<{ agent: Agent; entry: Schemas['MCPNativeEntry'] } | null>(null);
  const installed = (['codex', 'omp'] as const).filter((agent) => agents.includes(agent));
  const [draft, setDraft] = useState<Draft | null>(null);
  const [keyword, setKeyword] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const [receipt, setReceipt] = useState<Schemas['MCPOperation'] | null>(null);
  const previousOperation = useRef<Schemas['MCPOperation'] | undefined>(state.data?.operation);
  const operation = state.data?.operation;
  useEffect(() => {
    if (!operation || previousOperation.current === operation) return;
    const previous = previousOperation.current;
    previousOperation.current = operation;
    if (running && (previous || operation.id === receipt?.id) &&
        !['accepted', 'dispatched'].includes(operation.status) &&
        (previous?.id !== operation.id || previous?.status !== operation.status)) {
      void native.refetch({ cancelRefetch: false });
    }
  }, [running, operation, receipt?.id, native.refetch]);
  const target = draft?.target ?? installed[0] ?? 'codex';
  const targets = target === 'both' ? installed : installed.filter((agent) => agent === target);
  const nativeEntries = targets.flatMap((agent) => (native.data?.agents[agent]?.entries ?? []).map((entry) => ({ agent, entry })));
  const unconfirmedNativeAgents = targets.filter((agent) => native.data?.agents[agent]?.status !== 'current');
  const privateSources = sources.data?.items ?? [];
  const accepted = targets.flatMap((agent) => state.data?.snapshot.agents[agent] ?? []);
  const available = [...privateSources, ...accepted.filter((entry, index, entries) => isPublicMCP(entry.id) && entries.findIndex((item) => item.id === entry.id) === index)];
  const currentIds = (agent: Agent) => (state.data?.snapshot.agents[agent] ?? []).flatMap(entry => entry.id ? [entry.id] : []);
  const initial = targets.map(agent => ({ agent, ids: new Set(currentIds(agent)) }));
  function choice(sourceId: string) {
    if (draft && Object.hasOwn(draft.changes, sourceId)) return draft.changes[sourceId]!;
    const count = initial.filter(item => item.ids.has(sourceId)).length;
    return count === 0 ? false : count === targets.length ? true : 'mixed';
  }
  const orderedIds = new Set([...accepted.flatMap(entry => entry.id ? [entry.id] : []), ...Object.keys(draft?.changes ?? {})]);
  const availableIds = new Set(available.map(entry => entry.id));
  const selected = [...orderedIds].filter(id => availableIds.has(id) && choice(id) === true);
  const mixed = available.some(s => s.id && choice(s.id) === 'mixed');
  const sourceName = (id: string) => available.find(s => s.id === id)?.name ?? id;
  const needle = keyword.trim().toLowerCase();
  const visible = available.filter((source) => `${source.name} ${source.id}`.toLowerCase().includes(needle));
  const inFlight = state.data?.operation.status === 'accepted' || state.data?.operation.status === 'dispatched';
  const readingReceipt = !!receipt && operation?.id !== receipt.id && state.isFetching;
  const disabled = busy || inFlight || readingReceipt || native.data?.busy || !running || !state.isSuccess || !sources.isSuccess;
  const currentOperation = receipt && (operation?.id === receipt.id ? operation : readingReceipt ? receipt : null);

  function selectTarget(next: Target) {
    setDraft({ target: next, changes: {} });
  }

  async function apply() {
    if (disabled || uncertain || mixed || !targets.length || (!selected.length && !accepted.length)) return;
    setBusy(true);
    setError(null);
    const path = `/v1/containers/${encodeURIComponent(id)}/mcp`;
    const request = { agents: targets, sourceIds: selected, reload: true };
    const options = { method: 'POST', headers: { 'Content-Type': 'application/json' } };
    let submitting = false;
    try {
      const { confirmation } = await readJson<Schemas['MCPPreview']>(await authedFetch(`${path}/preview`, { ...options, body: JSON.stringify(request) }));
      submitting = true;
      setReceipt(null);
      const receipt = await readJson<Schemas['MCPOperation']>(await authedFetch(path, { ...options, body: JSON.stringify({ ...request, confirmation }) }));
      setReceipt(receipt);
      setDraft({ target, changes: {} });
    } catch (err) {
      setError(err);
      if (submitting) setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408));
    } finally {
      if (submitting) void state.refetch();
      setBusy(false);
    }
  }

  return (
    <section className="card stack">
      <div className="section-head">
        <h3>MCP</h3>
        <div className="row">
          <Link className="btn btn-ghost btn-small" to="/mcp">管理配置</Link>
          <button type="button" className="btn btn-ghost btn-icon-only btn-small" aria-label="刷新 MCP 状态" title="刷新 MCP 状态" disabled={busy || state.isFetching || sources.isFetching || native.isFetching} onClick={async () => {
            const [latest] = await Promise.all([state.refetch(), sources.refetch(), running ? native.refetch() : null]);
            if (latest.isSuccess) setUncertain(false);
          }}>
            <Icon name="refresh" size={14} className={state.isFetching || sources.isFetching || native.isFetching ? 'spin' : undefined} />
          </button>
        </div>
      </div>
      <ErrorBanner error={state.error ?? sources.error ?? error} />
      {sources.isPending || state.isPending ? <Loading /> : (sources.isError && !sources.data) || (state.isError && !state.data) ? null : installed.length === 0 ? (
        <p className="muted">没有可配置的 Agent</p>
      ) : (
        <>
          <div className="mcp-controls">
            <SelectMenu ariaLabel="MCP 目标 Agent" value={target === 'both' ? '' : target} disabled={disabled} options={[{ value: '', label: '全部 Agent' }, ...installed.map((agent) => ({ value: agent, label: AGENT_LABELS[agent] }))]} onChange={(value) => {
              if (value === '') selectTarget('both');
              else if (value === 'codex' || value === 'omp') selectTarget(value);
            }} />
            <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 MCP 配置" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
          </div>
          <ErrorBanner error={native.error} />
          {running && native.isPending ? <Loading /> : native.data ? <>
            {unconfirmedNativeAgents.length ? <span className="badge badge-warn">{unconfirmedNativeAgents.map((agent) => AGENT_LABELS[agent]).join(' / ')} · MCP 清单未确认</span> : null}
            {nativeEntries.length ? <div className="selection-list" role="group" aria-label="现有 MCP 配置">
              {nativeEntries.map(({ agent, entry }) => {
                const name = available.find((source) => source.id === entry.name)?.name ?? entry.name;
                const status = entry.state === 'missing' ? '缺失' : entry.source === 'native' ? null : entry.state === 'current' ? '与接受快照一致' : '与接受快照不同';
                return <button type="button" key={`${agent}:${entry.name}`} className="selection-option mcp-inventory-option" aria-haspopup="dialog" onClick={() => setDetail({ agent, entry })}>
                  <span className="selection-copy">
                    <span className="resource-name">{name}</span>
                    <span className="resource-meta">{AGENT_LABELS[agent]} · {nativeSourceLabel(entry)}{status ? ` · ${status}` : ''}</span>
                  </span>
                  <Icon name="arrow-right" size={14} />
                </button>;
              })}
            </div> : !unconfirmedNativeAgents.length ? <EmptyState icon="mcp"><strong>暂无 MCP</strong></EmptyState> : null}
          </> : null}
          {visible.length > 0 ? (
            <div className="selection-list" role="group" aria-label="选择 MCP">
              {visible.map((source) => {
                const checked = source.id ? choice(source.id) : false;
                return <button type="button" key={source.id} className="selection-option" aria-label={source.name} aria-pressed={checked} disabled={disabled || !source.id} onClick={() => {
                  if (!source.id) return;
                  setDraft({ target, changes: { ...draft?.changes, [source.id]: checked !== true } });
                }}>
                  <span className="selection-copy"><span className="resource-name">{source.name}</span><span className="resource-meta">{isPublicMCP(source.id) ? '团队共享 · ' : ''}{source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'} · v{source.revision}{source.enabled ? '' : ' · 停用'}</span></span>
                  <span className={checked ? 'badge' : 'resource-meta'}>{checked === 'mixed' ? '部分已选' : checked ? <><Icon name="check" size={12} /> 已选择</> : '选择'}</span>
                </button>;
              })}
            </div>
          ) : available.length > 0 ? (
            <div className="row"><span className="muted">没有匹配的 MCP</span>{needle ? <button type="button" className="btn btn-small" onClick={() => setKeyword('')}>清空搜索</button> : null}</div>
          ) : null}
          {targets.length > 1 && <div className="stack" aria-label="各 Agent 的变更">
            {initial.map(({ agent, ids }) => {
              const add = selected.filter(id => !ids.has(id));
              const remove = [...ids].filter(id => choice(id) === false || !availableIds.has(id));
              return add.length || remove.length ? <div className="env-stage" key={agent}><strong>{AGENT_LABELS[agent]}</strong>
                {add.length > 0 && <span>新增：{add.map(sourceName).join('、')}</span>}{remove.length > 0 && <span>移除：{remove.map(sourceName).join('、')}</span>}</div> : null;
            })}
          </div>}
          <div className="mcp-actions">
            <button type="button" className={selected.length === 0 && accepted.length > 0 && !mixed ? 'btn btn-danger' : 'btn btn-primary'} disabled={disabled || uncertain || mixed || targets.length === 0 || (selected.length === 0 && accepted.length === 0)} onClick={() => void apply()}>{busy ? '提交中…' : readingReceipt || inFlight ? '已受理，处理中…' : !mixed && selected.length === 0 && accepted.length > 0 ? '清空托管 MCP' : '应用 MCP'}</button>
          </div>
          {!mixed && selected.length === 0 && accepted.length > 0 && <p className="muted">清空所选 Agent 的平台托管 MCP；非托管配置不变。</p>}
          {uncertain || receipt ? (
            <div className="application-feedback" role="status" aria-label="本次应用结果">
              <span className="resource-meta">本次应用</span>
              {currentOperation ? <>
                {readingReceipt ? <span>已受理，正在回读…</span> : currentOperation.status === 'partial' ? <span>部分结果待核实</span> : <StatusBadge value={currentOperation.status} />}
                {currentOperation.agents.map((agent) => <div className="env-stage" key={agent}>
                  <span>{AGENT_LABELS[agent]}</span>
                  <span>文件交付 <StatusBadge value={currentOperation.delivery[agent] ?? 'unknown'} /></span>
                  {currentOperation.reload && !readingReceipt && !inFlight && currentOperation.delivery[agent] !== 'failed' ? <span>{mcpRefreshSummary(currentOperation.native?.[agent])}</span> : null}
                </div>)}
                <span>连接 <StatusBadge value={currentOperation.connection} /></span>
                <span>注册 <StatusBadge value={currentOperation.registration} /></span>
                <span>原生采用 <StatusBadge value={currentOperation.adoption} /></span>
              </> : <span className="resource-meta">结果未知。请回读 MCP 状态核实。</span>}
            </div>
          ) : null}
        </>
      )}
      {detail ? <Dialog title="MCP 原生配置" onDismiss={() => setDetail(null)}>
        <div className="stack"><div className="field-grid">
          <Field label="Agent">{AGENT_LABELS[detail.agent]}</Field><Field label="来源">{nativeSourceLabel(detail.entry)}{detail.entry.source === 'native' ? ' · 只读' : ''}</Field>
          <div className="span-2"><Field label="名称"><span className="mono">{detail.entry.name}</span></Field></div>
          <Field label="配置格式">{detail.entry.supported ? detail.entry.config?.transport : '未支持'}</Field><Field label="连接">未知</Field>
        </div>{detail.entry.config ? <details><summary>原生配置</summary><pre className="env-code-block">{JSON.stringify(detail.entry.config, null, 2)}</pre></details> : null}
        <div className="dialog-actions"><button className="btn" onClick={() => setDetail(null)}>关闭</button></div></div>
      </Dialog> : null}
    </section>
  );
}

function mcpRefreshSummary(native?: Schemas['MCPRefreshEvidence']): string {
  if (!native) return assemblyReloadSummary();
  if (native.discovery.status !== 'succeeded') return assemblyReloadSummary();
  if (native.sessions.length === 0) return '没有匹配的会话。';
  const refreshed = native.sessions.filter((session) => session.status === 'succeeded').length;
  const nextStart = native.sessions.filter((session) => session.status === 'skipped' && session.reason === 'next-start').length;
  const pending = native.sessions.length - refreshed - nextStart;
  return `已确认刷新 ${refreshed} 个会话。${nextStart ? ` ${nextStart} 个已停止的会话等待下次启动。` : ''}${pending ? ` 其余 ${pending} 个结果待核实。` : ''}`;
}
