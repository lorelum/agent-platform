import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu, StatusBadge } from '../../shared/ui';
import type { IconName } from '../../shared/ui';
import { listMCPSources } from './mcp-api';
import { AssemblyReload, AssemblyReloadChoice, assemblyReloadSummary } from './AssemblyReload';
import './config-pages.css';

type Agent = 'codex' | 'omp';
type Target = Agent | 'both';
type Draft = { target: Target; ids: string[]; reload: boolean };
const AGENT_LABELS: Record<Agent, string> = { codex: 'Codex', omp: 'OMP' };
const isPublicMCP = (id?: string) => id?.startsWith('public-') === true;
const nativeSourceLabel = (entry: Schemas['MCPNativeEntry']) =>
  entry.source === 'platform' ? (isPublicMCP(entry.name) ? '团队共享' : '平台管理') : '非托管';
type ChangeAction = '添加' | '更新' | '保留' | '停用' | '移除';
const CHANGE_STYLES: Record<ChangeAction, { icon: IconName; className: string }> = {
  添加: { icon: 'plus', className: 'badge-ok' },
  更新: { icon: 'refresh', className: 'mcp-change-update' },
  保留: { icon: 'check', className: 'badge-neutral' },
  停用: { icon: 'power', className: 'badge-warn' },
  移除: { icon: 'x', className: 'badge-error' },
};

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
  const [preview, setPreview] = useState<Schemas['MCPPreview'] | null>(null);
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
  const isSelectable = (sourceId: string) => isPublicMCP(sourceId) || privateSources.some((source) => source.id === sourceId);
  const available = [...privateSources, ...accepted.filter((entry, index, entries) => isPublicMCP(entry.id) && entries.findIndex((item) => item.id === entry.id) === index)];
  const currentIds = [...new Set(accepted.flatMap((entry) => entry.id && isSelectable(entry.id) ? [entry.id] : []))];
  const selected = draft?.ids ?? currentIds;
  const reload = draft?.reload ?? false;
  const needle = keyword.trim().toLowerCase();
  const visible = available.filter((source) => `${source.name} ${source.id}`.toLowerCase().includes(needle));
  const inFlight = state.data?.operation.status === 'accepted' || state.data?.operation.status === 'dispatched';
  const readingReceipt = !!receipt && operation?.id !== receipt.id && state.isFetching;
  const disabled = busy || inFlight || readingReceipt || native.data?.busy || !running || !state.isSuccess || !sources.isSuccess;
  const currentOperation = receipt && (operation?.id === receipt.id ? operation : readingReceipt ? receipt : null);
  const changes = preview?.agents.flatMap((agent) => {
    const previous = state.data?.snapshot.agents[agent] ?? [];
    return [
      ...preview.sources.map((source) => {
        const prior = previous.find((entry) => entry.id === source.id);
        const action: ChangeAction = !source.enabled ? '停用' : !prior ? '添加' : prior.revision !== source.revision ? '更新' : '保留';
        return { agent, source, action };
      }),
      ...previous.filter((source) => !preview.sourceIds.includes(source.id ?? '')).map((source) => {
        const action: ChangeAction = '移除';
        return { agent, source, action };
      }),
    ];
  }) ?? [];

  function selectTarget(next: Target) {
    const nextAgents = next === 'both' ? installed : [next];
    const entries = nextAgents.flatMap((agent) => state.data?.snapshot.agents[agent] ?? []);
    const ids = [...new Set(entries.flatMap((entry) => entry.id && isSelectable(entry.id) ? [entry.id] : []))];
    setDraft({ target: next, ids, reload });
  }

  async function prepare() {
    if (disabled || uncertain || preview || !targets.length) return;
    setBusy(true);
    setError(null);
    try {
      setPreview(await readJson<Schemas['MCPPreview']>(await authedFetch(`/v1/containers/${id}/mcp/preview`, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agents: targets, sourceIds: selected, reload }),
      })));
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function apply() {
    if (!preview || disabled) return;
    setBusy(true);
    setError(null);
    setUncertain(false);
    setReceipt(null);
    try {
      const receipt = await readJson<Schemas['MCPOperation']>(await authedFetch(`/v1/containers/${id}/mcp`, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agents: preview.agents, sourceIds: preview.sourceIds, reload: preview.reload, confirmation: preview.confirmation }),
      }));
      setReceipt(receipt);
      setDraft({ target, ids: preview.sourceIds, reload: preview.reload });
      setPreview(null);
    } catch (err) {
      setError(err);
      setPreview(null);
      setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408));
    } finally {
      void state.refetch();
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
      <ErrorBanner error={state.error ?? sources.error ?? (!preview ? error : null)} />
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
                const checked = !!source.id && selected.includes(source.id);
                return <button type="button" key={source.id} className="selection-option" aria-label={source.name} aria-pressed={checked} disabled={disabled || !source.id} onClick={() => {
                  if (!source.id) return;
                  setDraft({ target, ids: checked ? selected.filter((value) => value !== source.id) : [...selected, source.id], reload });
                }}>
                  <span className="selection-copy"><span className="resource-name">{source.name}</span><span className="resource-meta">{isPublicMCP(source.id) ? '团队共享 · ' : ''}{source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'} · v{source.revision}{source.enabled ? '' : ' · 停用'}</span></span>
                  <span className={checked ? 'badge' : 'resource-meta'}>{checked ? <><Icon name="check" size={12} /> 已选择</> : '选择'}</span>
                </button>;
              })}
            </div>
          ) : available.length > 0 ? (
            <div className="row"><span className="muted">没有匹配的 MCP</span>{needle ? <button type="button" className="btn btn-small" onClick={() => setKeyword('')}>清空搜索</button> : null}</div>
          ) : null}
          <div className="mcp-actions">
            <AssemblyReload reload={reload} disabled={disabled || !!preview} onChange={(value) => setDraft({ target, ids: selected, reload: value })} />
            <button type="button" className={selected.length === 0 && accepted.length > 0 ? 'btn btn-danger' : 'btn btn-primary'} disabled={disabled || uncertain || !!preview || targets.length === 0 || (selected.length === 0 && accepted.length === 0)} onClick={() => void prepare()}>{busy && !preview ? '正在生成预览…' : readingReceipt || inFlight ? '已受理，处理中…' : selected.length === 0 && accepted.length > 0 ? '预览清除' : '预览应用'}</button>
          </div>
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
        </div>{detail.entry.config ? <pre className="env-code-block">{JSON.stringify(detail.entry.config, null, 2)}</pre> : null}
        <div className="dialog-actions"><button className="btn" onClick={() => setDetail(null)}>关闭</button></div></div>
      </Dialog> : null}
      {preview ? (
        <Dialog title={preview.sourceIds.length ? '确认应用 MCP' : '确认清除 MCP'} onDismiss={() => setPreview(null)} dismissDisabled={busy} wide>
          <div className="stack">
            <Field label="目标 Agent">{preview.agents.map((agent) => AGENT_LABELS[agent]).join(' + ')}</Field>
            <AssemblyReloadChoice reload={preview.reload} clear={preview.sourceIds.length === 0} />
            <div className="table-scroll">
              <table className="table mcp-confirm-table">
                <thead><tr><th>Agent</th><th>MCP</th><th>变更</th></tr></thead>
                <tbody>{changes.map(({ agent, source, action }) => (
                  <tr key={`${agent}:${source.id}`}>
                    <td>{AGENT_LABELS[agent]}</td>
                    <td><div className="mcp-confirm-name"><span className="resource-name">{source.name}</span><span className="resource-id">v{source.revision}</span></div></td>
                    <td><span className={`badge ${CHANGE_STYLES[action].className}`}><Icon name={CHANGE_STYLES[action].icon} size={12} className="status-icon" />{action}</span></td>
                  </tr>
                ))}</tbody>
              </table>
            </div>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button>
              <button type="button" className={preview.sourceIds.length ? 'btn btn-primary' : 'btn btn-danger'} disabled={disabled} onClick={() => void apply()}>{busy ? '提交中…' : preview.sourceIds.length ? '确认应用' : '确认清除'}</button>
            </div>
          </div>
        </Dialog>
      ) : null}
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
