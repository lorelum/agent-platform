import { useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, ErrorBanner, Field, Icon, Loading, StatusBadge, ToggleSwitch } from '../../shared/ui';
import type { IconName } from '../../shared/ui';
import { listMCPSources } from './mcp-api';
import './config-pages.css';

type Agent = 'codex' | 'omp';
type Target = Agent | 'both';
type Draft = { target: Target; ids: string[]; reload: boolean };
const AGENT_LABELS: Record<Agent, string> = { codex: 'Codex', omp: 'OMP' };
type ChangeAction = '添加' | '更新' | '保留' | '停用' | '移除';
const CHANGE_STYLES: Record<ChangeAction, { icon: IconName; className: string }> = {
  添加: { icon: 'plus', className: 'badge-ok' },
  更新: { icon: 'refresh', className: 'mcp-change-update' },
  保留: { icon: 'check', className: 'badge-neutral' },
  停用: { icon: 'power', className: 'badge-warn' },
  移除: { icon: 'x', className: 'badge-error' },
};

export function InitialMCP({ agents, value, onChange }: { agents: Agent[]; value: Schemas['MCPSelection'][]; onChange: (value: Schemas['MCPSelection'][]) => void }) {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  return (
    <div className="form-field">
      <span>首次 MCP</span>
      <ErrorBanner error={sources.error} />
      <div className="selection-list">
        {sources.data?.items.filter((source) => source.enabled).map((source) => (
          <div className="selection-option" key={source.id}>
            <div className="selection-copy"><span className="resource-name">{source.name}</span><span className="resource-meta">{source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'}</span></div>
            <div className="row">{agents.map((agent) => {
              const selected = value.some((selection) => selection.sourceId === source.id && selection.agents.includes(agent));
              return <button key={agent} type="button" className={selected ? 'btn btn-primary btn-small' : 'btn btn-small'} aria-label={`${source.name} · ${AGENT_LABELS[agent]}`} aria-pressed={selected} disabled={!source.id} onClick={() => {
                if (!source.id) return;
                const previous = value.find((selection) => selection.sourceId === source.id)?.agents ?? [];
                const next = selected ? previous.filter((item) => item !== agent) : [...previous, agent];
                onChange([...value.filter((selection) => selection.sourceId !== source.id), ...(next.length ? [{ sourceId: source.id, agents: next }] : [])]);
              }}>{AGENT_LABELS[agent]}</button>;
            })}</div>
          </div>
        ))}
      </div>
    </div>
  );
}

export function MCPPanel({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources });
  const state = useQuery({
    queryKey: ['worker-mcp', id],
    queryFn: async () => readJson<Schemas['MCPState']>(await authedFetch(`/v1/containers/${id}/mcp`)),
    refetchInterval: (query) => ['accepted', 'dispatched'].includes(query.state.data?.operation.status ?? '') ? 2000 : false,
  });
  const installed = (['codex', 'omp'] as const).filter((agent) => agents.includes(agent));
  const [draft, setDraft] = useState<Draft | null>(null);
  const [keyword, setKeyword] = useState('');
  const [preview, setPreview] = useState<Schemas['MCPPreview'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [uncertain, setUncertain] = useState(false);
  const [submittedId, setSubmittedId] = useState<string | null>(null);
  const target = draft?.target ?? installed[0] ?? 'codex';
  const targets = target === 'both' ? installed : installed.filter((agent) => agent === target);
  const available = sources.data?.items ?? [];
  const accepted = targets.flatMap((agent) => state.data?.snapshot.agents[agent] ?? []);
  const currentIds = [...new Set(accepted.flatMap((entry) => entry.id && available.some((source) => source.id === entry.id) ? [entry.id] : []))];
  const selected = draft?.ids ?? currentIds;
  const reload = draft?.reload ?? false;
  const needle = keyword.trim().toLowerCase();
  const visible = available.filter((source) => `${source.name} ${source.id}`.toLowerCase().includes(needle));
  const inFlight = state.data?.operation.status === 'accepted' || state.data?.operation.status === 'dispatched';
  const disabled = busy || inFlight || !running || !state.isSuccess || !sources.isSuccess;
  // Persisted operation state gates concurrent writes, but only this card's submission is displayed.
  const currentOperation = submittedId && state.data?.operation.id === submittedId ? state.data.operation : null;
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
    const ids = [...new Set(entries.flatMap((entry) => entry.id && available.some((source) => source.id === entry.id) ? [entry.id] : []))];
    setDraft({ target: next, ids, reload: false });
  }

  async function prepare() {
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
    if (!preview || busy) return;
    setBusy(true);
    setError(null);
    setUncertain(false);
    let acceptedRequest = false;
    try {
      const receipt = await readJson<Schemas['MCPOperation']>(await authedFetch(`/v1/containers/${id}/mcp`, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agents: preview.agents, sourceIds: preview.sourceIds, reload: preview.reload, confirmation: preview.confirmation }),
      }));
      setSubmittedId(receipt.id);
      acceptedRequest = true;
      setPreview(null);
    } catch (err) {
      setError(err);
      if (!(err instanceof ApiError && err.status >= 400 && err.status < 500)) {
        setUncertain(true);
        setPreview(null);
      }
    } finally {
      await state.refetch();
      if (acceptedRequest) setDraft({ target, ids: preview.sourceIds, reload: false });
      setBusy(false);
    }
  }

  return (
    <section className="card stack">
      <div className="section-head">
        <h3>MCP</h3>
        <div className="row">
          <Link className="btn btn-ghost btn-small" to="/mcp">管理配置</Link>
          <button type="button" className="btn btn-ghost btn-icon-only btn-small" aria-label="刷新 MCP 状态" title="刷新 MCP 状态" disabled={busy || state.isFetching || sources.isFetching} onClick={() => { void state.refetch(); void sources.refetch(); }}>
            <Icon name="refresh" size={14} className={state.isFetching || sources.isFetching ? 'spin' : undefined} />
          </button>
        </div>
      </div>
      <ErrorBanner error={state.error ?? sources.error ?? (!preview ? error : null)} />
      {sources.isPending || state.isPending ? <Loading /> : (sources.isError && !sources.data) || (state.isError && !state.data) ? null : installed.length === 0 ? (
        <p className="muted">没有可配置的 Agent</p>
      ) : (
        <>
          <div className="mcp-controls">
            <div className="config-tabs" role="group" aria-label="MCP 目标 Agent">
              {installed.map((agent) => <button key={agent} type="button" className={target === agent ? 'config-tab active' : 'config-tab'} aria-pressed={target === agent} disabled={disabled} onClick={() => selectTarget(agent)}>{AGENT_LABELS[agent]}</button>)}
              {installed.length === 2 ? <button type="button" className={target === 'both' ? 'config-tab active' : 'config-tab'} aria-pressed={target === 'both'} disabled={disabled} onClick={() => selectTarget('both')}>Codex + OMP</button> : null}
            </div>
            <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 MCP 配置" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
          </div>
          {visible.length > 0 ? (
            <div className="selection-list" role="group" aria-label="选择 MCP">
              {visible.map((source) => {
                const checked = !!source.id && selected.includes(source.id);
                return <button type="button" key={source.id} className="selection-option" aria-label={source.name} aria-pressed={checked} disabled={disabled || !source.id} onClick={() => {
                  if (!source.id) return;
                  setDraft({ target, ids: checked ? selected.filter((value) => value !== source.id) : [...selected, source.id], reload });
                }}>
                  <span className="selection-copy"><span className="resource-name">{source.name}</span><span className="resource-meta">{source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'} · v{source.revision}{source.enabled ? '' : ' · 停用'}</span></span>
                  <span className={checked ? 'badge' : 'resource-meta'}>{checked ? <><Icon name="check" size={12} /> 已选择</> : '选择'}</span>
                </button>;
              })}
            </div>
          ) : (
            <div className="row"><span className="muted">{available.length === 0 ? '暂无 MCP 配置' : '没有匹配的 MCP'}</span>{needle ? <button type="button" className="btn btn-small" onClick={() => setKeyword('')}>清空搜索</button> : null}</div>
          )}
          <div className="mcp-actions">
            <ToggleSwitch label="同时 Reload 会话" checked={reload} disabled={disabled} onCheckedChange={(checked) => setDraft({ target, ids: selected, reload: checked })} />
            <button type="button" className={selected.length === 0 && accepted.length > 0 ? 'btn btn-danger' : 'btn btn-primary'} disabled={disabled || targets.length === 0 || (selected.length === 0 && accepted.length === 0)} onClick={() => void prepare()}>{busy ? '处理中…' : inFlight ? '执行中…' : selected.length === 0 && accepted.length > 0 ? '清除配置' : '应用'}</button>
          </div>
          {uncertain || currentOperation || submittedId ? (
            <div className="application-feedback" role="status" aria-label="本次应用结果">
              <span className="resource-meta">本次应用</span>
              <StatusBadge value={uncertain ? 'unknown' : currentOperation?.status ?? 'accepted'} />
              {uncertain ? <span className="resource-meta">请刷新核对</span> : currentOperation ? (
                <span className="badge"><Icon name="network" size={14} />连接未确认</span>
              ) : <span className="resource-meta">等待状态</span>}
            </div>
          ) : null}
        </>
      )}
      {preview ? (
        <Dialog title={preview.sourceIds.length ? '确认应用 MCP' : '确认清除 MCP'} onDismiss={() => setPreview(null)} dismissDisabled={busy} wide>
          <div className="stack">
            <div className="env-facts"><Field label="目标 Agent">{preview.agents.map((agent) => AGENT_LABELS[agent]).join(' + ')}</Field><Field label="应用方式">{preview.reload ? '应用并 Reload' : '只应用'}</Field></div>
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
            {preview.reload ? <p>将中断并重载 {preview.agents.map((agent) => AGENT_LABELS[agent]).join(' / ')} 的未归档顶层会话，不自动续跑。</p> : null}
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button>
              <button type="button" className={preview.sourceIds.length ? 'btn btn-primary' : 'btn btn-danger'} disabled={busy} onClick={() => void apply()}>{busy ? '提交中…' : preview.sourceIds.length ? '确认应用' : '确认清除'}</button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </section>
  );
}
