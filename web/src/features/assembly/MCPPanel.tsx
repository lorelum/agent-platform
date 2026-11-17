import { useEffect, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu, StatusBadge, ToggleSwitch } from '../../shared/ui';
import type { IconName } from '../../shared/ui';
import { listMCPSources } from './mcp-api';
import { AcceptedResourceTags, ResourcePicker } from './ResourceLibrary'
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
  const native = useQuery({
    queryKey: ['worker-mcp-native', id],
    queryFn: async () => readJson<Schemas['MCPNativeState']>(await authedFetch(`/v1/containers/${id}/mcp/native`)),
    enabled: running,
    refetchOnWindowFocus: false,
  });
  const [detail, setDetail] = useState<{ agent: Agent; entry: Schemas['MCPNativeEntry'] } | null>(null);
  useEffect(() => { if (running && !['accepted', 'dispatched'].includes(state.data?.operation.status ?? '')) void native.refetch(); }, [running, state.data?.operation.id, state.data?.operation.status]);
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
  const nativeEntries = targets.flatMap((agent) => (native.data?.agents[agent]?.entries ?? []).map((entry) => ({ agent, entry })));
  const unconfirmedNativeAgents = targets.filter((agent) => native.data?.agents[agent]?.status !== 'current');
  const privateSources = sources.data?.items ?? [];
  const acceptedSources = targets.flatMap((agent) => state.data?.snapshot.agents[agent] ?? []);
  const available = [...privateSources, ...acceptedSources.filter((entry, index, entries) => entry.id?.startsWith('public-') && !privateSources.some((source) => source.id === entry.id) && entries.findIndex((item) => item.id === entry.id) === index)];
  const accepted = targets.flatMap((agent) => state.data?.snapshot.agents[agent] ?? []);
  const currentIds = [...new Set(accepted.flatMap((entry) => entry.id && available.some((source) => source.id === entry.id) ? [entry.id] : []))];
  const selected = draft?.ids ?? currentIds;
  const reload = draft?.reload ?? false;
  const needle = keyword.trim().toLowerCase();
  const visible = available.filter((source) => `${source.name} ${source.id}`.toLowerCase().includes(needle));
  const inFlight = state.data?.operation.status === 'accepted' || state.data?.operation.status === 'dispatched';
  const disabled = busy || inFlight || native.data?.busy || !running || !state.isSuccess || !sources.isSuccess;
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
          <div className="row"><ResourcePicker kind="mcp" worker={id} agents={agents} disabled={disabled} onApplied={() => { setDraft(null); void state.refetch(); void native.refetch(); }}>{() => <div className="stack">
            <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 MCP 配置" value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
          {visible.length > 0 ? (
            <div className="selection-list" role="group" aria-label="选择 MCP">
              {visible.map((source) => {
                const checked = !!source.id && selected.includes(source.id);
                return <button type="button" key={source.id} className="selection-option" aria-label={source.name} aria-pressed={checked} disabled={disabled || !source.id} onClick={() => {
                  if (!source.id) return;
                  setDraft({ target, ids: checked ? selected.filter((value) => value !== source.id) : [...selected, source.id], reload });
                }}>
                  <span className="selection-copy"><span className="resource-name">{source.name}{source.id?.startsWith('public-') ? <span className="resource-origin">团队共享</span> : null}</span><span className="resource-meta">{source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'} · v{source.revision}{source.enabled ? '' : ' · 停用'}</span></span>
                  <span className={checked ? 'badge' : 'resource-meta'}>{checked ? <><Icon name="check" size={12} /> 已选择</> : '选择'}</span>
                </button>;
              })}
            </div>
          ) : available.length > 0 ? (
            <div className="row"><span className="muted">没有匹配的 MCP</span>{needle ? <button type="button" className="btn btn-small" onClick={() => setKeyword('')}>清空搜索</button> : null}</div>
          ) : null}
          {!available.length ? <p className="muted">暂无个人连接，可以从团队共享中选用。</p> : null}
          </div>}</ResourcePicker><span className="resource-meta">已选 {selected.length} 个连接</span></div>
          <Link className="btn btn-ghost btn-small" to="/mcp">管理配置</Link>
          <button type="button" className="btn btn-ghost btn-icon-only btn-small" aria-label="刷新 MCP 状态" title="刷新 MCP 状态" disabled={busy || state.isFetching || sources.isFetching || native.isFetching} onClick={() => { void state.refetch(); void sources.refetch(); if (running) void native.refetch(); }}>
            <Icon name="refresh" size={14} className={state.isFetching || sources.isFetching || native.isFetching ? 'spin' : undefined} />
          </button>
        </div>
      </div>
      <ErrorBanner error={state.error ?? sources.error ?? (!preview ? error : null)} />
      <AcceptedResourceTags kind="mcp" worker={id} agents={agents} />
      {sources.isPending || state.isPending ? <Loading /> : (sources.isError && !sources.data) || (state.isError && !state.data) ? null : installed.length === 0 ? (
        <p className="muted">没有可配置的 Agent</p>
      ) : (
        <>
          <div className="mcp-controls">
            <SelectMenu ariaLabel="MCP 目标 Agent" value={target === 'both' ? '' : target} disabled={disabled} options={[{ value: '', label: '全部 Agent' }, ...installed.map((agent) => ({ value: agent, label: AGENT_LABELS[agent] }))]} onChange={(value) => {
              if (value === '') selectTarget('both');
              else if (value === 'codex' || value === 'omp') selectTarget(value);
            }} />
          </div>
          <ErrorBanner error={native.error} />
          {running && native.isPending ? <Loading /> : native.data ? <>
            {unconfirmedNativeAgents.length ? <span className="badge badge-warn">{unconfirmedNativeAgents.map((agent) => AGENT_LABELS[agent]).join(' / ')} · MCP 清单未确认</span> : null}
            {nativeEntries.length ? <div className="table-scroll"><table className="table">
              <thead><tr><th>名称</th><th>Agent</th><th>来源</th><th>配置</th><th>连接</th></tr></thead>
              <tbody>{nativeEntries.map(({ agent, entry }) => <tr key={`${agent}:${entry.name}`}>
                <td><button className="config-name" onClick={() => setDetail({ agent, entry })}><span className="resource-name">{available.find((source) => source.id === entry.name)?.name ?? entry.name}</span><span className="resource-id mono">{entry.name}</span></button></td>
                <td>{AGENT_LABELS[agent]}</td><td>{entry.source === 'platform' ? '平台管理' : '非平台管理'}</td>
                <td><span className={`badge${entry.state === 'current' ? ' badge-ok' : ' badge-warn'}`}>{entry.source === 'native' && entry.state !== 'missing' ? '非托管' : entry.state === 'current' ? '与接受快照一致' : entry.state === 'missing' ? '缺失' : '与接受快照不同'}</span></td><td>未知</td>
              </tr>)}</tbody>
            </table></div> : !unconfirmedNativeAgents.length ? <EmptyState icon="mcp"><strong>暂无 MCP</strong></EmptyState> : null}
          </> : null}
          <div className="mcp-actions">
            <ToggleSwitch label="同时 Reload 会话" checked={reload} disabled={disabled} onCheckedChange={(checked) => setDraft({ target, ids: selected, reload: checked })} />
            <button type="button" className={selected.length === 0 && accepted.length > 0 ? 'btn btn-danger' : 'btn btn-primary'} disabled={disabled || targets.length === 0 || (selected.length === 0 && accepted.length === 0)} onClick={() => void prepare()}>{busy ? '处理中…' : inFlight ? '执行中…' : selected.length === 0 && accepted.length > 0 ? '清除配置' : '应用'}</button>
          </div>
          {uncertain || currentOperation || submittedId ? (
            <div className="application-feedback" role="status" aria-label="本次应用结果">
              <span className="resource-meta">本次应用</span>
              <StatusBadge value={uncertain ? 'unknown' : currentOperation?.status ?? 'accepted'} />
              {currentOperation ? currentOperation.agents.map((agent) => <span className="badge" key={agent}>{AGENT_LABELS[agent]} · {currentOperation.delivery[agent] === 'succeeded' ? '配置已交付' : currentOperation.delivery[agent] === 'failed' ? '失败' : '结果未知'}</span>) : <span className="resource-meta">结果未知</span>}
            </div>
          ) : null}
        </>
      )}
      {detail ? <Dialog title="MCP 原生配置" onDismiss={() => setDetail(null)}>
        <div className="stack"><div className="field-grid">
          <Field label="Agent">{AGENT_LABELS[detail.agent]}</Field><Field label="来源">{detail.entry.source === 'platform' ? '平台管理' : '非平台管理 · 只读'}</Field>
          <div className="span-2"><Field label="名称"><span className="mono">{detail.entry.name}</span></Field></div>
          <Field label="配置格式">{detail.entry.supported ? detail.entry.config?.transport : '未支持'}</Field><Field label="连接">未知</Field>
          <Field label="生效">{reload ? '显式 Reload' : '原生加载 / 新会话'}</Field>
        </div>{detail.entry.config ? <pre className="env-code-block">{JSON.stringify(detail.entry.config, null, 2)}</pre> : null}
        <div className="dialog-actions"><button className="btn" onClick={() => setDetail(null)}>关闭</button></div></div>
      </Dialog> : null}
      {preview ? (
        <Dialog title={preview.sourceIds.length ? '确认应用 MCP' : '确认清除 MCP'} onDismiss={() => setPreview(null)} dismissDisabled={busy} wide>
          <div className="stack">
            <div className="env-facts"><Field label="目标 Agent">{preview.agents.map((agent) => AGENT_LABELS[agent]).join(' + ')}</Field><Field label="应用方式">{preview.reload ? 'Reload · 中断会话，不续跑' : '只应用'}</Field></div>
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
              <button type="button" className={preview.sourceIds.length ? 'btn btn-primary' : 'btn btn-danger'} disabled={busy} onClick={() => void apply()}>{busy ? '提交中…' : preview.sourceIds.length ? '确认应用' : '确认清除'}</button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </section>
  );
}
