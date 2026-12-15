import { useCallback, useEffect, useRef, useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { ApiError, authedFetch, readJson } from '@/api/client';
import { StatusBadge } from '@/components/Badge';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Disclosure, EmptyState, Field, Loading } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { listMCPSources } from './api';
import { assemblyReloadSummary } from '@/features/resources/AssemblyReload';
import { useOptionalAssemblyFeedback } from '@/app/AssemblyFeedback';

type Agent = 'codex' | 'omp';
type Target = Agent | 'both';
type Draft = { target: Target; changes: Record<string, boolean> };
const AGENT_LABELS: Record<Agent, string> = { codex: 'Codex', omp: 'OMP' };
const isPublicMCP = (id?: string) => id?.startsWith('public-') === true;
const nativeSourceLabel = (entry: Schemas['MCPNativeEntry']) =>
  entry.source === 'platform' ? (isPublicMCP(entry.name) ? '团队共享' : '平台管理') : '非托管';

export function MCPPanel({
  id,
  workerName,
  running,
  agents,
}: {
  id: string;
  workerName?: string;
  running: boolean;
  agents: string[];
}) {
  const toast = useToast();
  const feedback = useOptionalAssemblyFeedback();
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
  const reportedTerminalRef = useRef<string | null>(null);
  const operation = state.data?.operation;

  const makeReread = useCallback(
    function createReread(opId: string, label: string | undefined, clearing: boolean): () => void {
      return () => {
        void (async () => {
          try {
            const [latest] = await Promise.all([
              state.refetch(),
              running ? native.refetch() : Promise.resolve(null),
            ]);
            if (!feedback) return;
            if (latest.isError) {
              feedback.report({
                kind: 'mcp',
                workerId: id,
                workerName,
                operationId: opId,
                label,
                outcome: { status: 'unknown', reason: 'MCP 状态查询失败，请稍后重试。' },
                onReread: createReread(opId, label, clearing),
              });
              return;
            }
            const latestOp = latest.data?.operation;
            if (!latestOp || latestOp.id !== opId) {
              feedback.report({
                kind: 'mcp',
                workerId: id,
                workerName,
                operationId: opId,
                label,
                outcome: { status: 'unknown', reason: '未找到本次 MCP 操作的结果。' },
                onReread: createReread(opId, label, clearing),
              });
              return;
            }
            if (latestOp.status === 'accepted' || latestOp.status === 'dispatched') {
              feedback.report({
                kind: 'mcp',
                workerId: id,
                workerName,
                operationId: opId,
                label,
                outcome: { status: 'unknown', reason: 'MCP 操作仍在处理中，请稍后再次回读。' },
                onReread: createReread(opId, label, clearing),
              });
              return;
            }
            const nextStatus =
              latestOp.status === 'completed'
                ? 'succeeded'
                : latestOp.status === 'partial'
                  ? 'partial'
                  : 'unknown';
            reportedTerminalRef.current = `${latestOp.id}:${latestOp.status}`;
            feedback.report({
              kind: 'mcp',
              workerId: id,
              workerName,
              operationId: opId,
              label,
              outcome: {
                status: nextStatus,
                reason: mcpOutcomeReason(latestOp, clearing),
              },
              onReread: nextStatus === 'unknown' ? createReread(opId, label, clearing) : undefined,
            });
          } catch {
            feedback?.report({
              kind: 'mcp',
              workerId: id,
              workerName,
              operationId: opId,
              label,
              outcome: { status: 'unknown', reason: 'MCP 状态查询失败，请稍后重试。' },
              onReread: createReread(opId, label, clearing),
            });
          }
        })();
      };
    },
    [feedback, id, native, running, state, workerName],
  );

  useEffect(() => {
    if (!operation || previousOperation.current === operation) return;
    const previous = previousOperation.current;
    previousOperation.current = operation;
    if (
      running && (previous || operation.id === receipt?.id) &&
      !['accepted', 'dispatched'].includes(operation.status) &&
      (previous?.id !== operation.id || previous?.status !== operation.status)
    ) {
      void native.refetch({ cancelRefetch: false });
      const terminalKey = `${operation.id}:${operation.status}`;
      if (
        operation.id === receipt?.id &&
        reportedTerminalRef.current !== terminalKey &&
        (!previous || previous.id !== operation.id || ['accepted', 'dispatched'].includes(previous.status))
      ) {
        reportedTerminalRef.current = terminalKey;
        const mapped =
          operation.status === 'completed'
            ? 'succeeded'
            : operation.status === 'partial'
              ? 'partial'
              : 'unknown';
        if (feedback) {
          const opId = operation.id || `local-mcp-${Date.now()}`;
          feedback.report({
            kind: 'mcp',
            workerId: id,
            workerName,
            operationId: opId,
            outcome: {
              status: mapped,
              reason: mcpOutcomeReason(operation, false),
            },
            onReread: operation.id && mapped === 'unknown' ? makeReread(operation.id, undefined, false) : undefined,
          });
        } else {
          if (operation.status === 'completed') toast.success('MCP 应用已完成');
          else if (operation.status === 'partial' || operation.status === 'unknown') toast.warning('MCP 应用结果待核实');
        }
      }
    }
  }, [feedback, id, makeReread, running, operation, receipt?.id, native, toast, workerName]);

  const target = draft?.target ?? installed[0] ?? 'codex';
  const targets = target === 'both' ? installed : installed.filter((agent) => agent === target);
  const nativeEntries = targets.flatMap((agent) => (native.data?.agents?.[agent]?.entries ?? []).map((entry) => ({ agent, entry })));
  const unconfirmedNativeAgents = targets.filter((agent) => native.data?.agents?.[agent]?.status !== 'current');
  const privateSources = sources.data?.items ?? [];
  const accepted = targets.flatMap((agent) => state.data?.snapshot?.agents?.[agent] ?? []);
  const available = [...privateSources, ...accepted.filter((entry, index, entries) => isPublicMCP(entry.id) && entries.findIndex((item) => item.id === entry.id) === index)];
  const currentIds = (agent: Agent) => (state.data?.snapshot?.agents?.[agent] ?? []).flatMap((entry) => entry.id ? [entry.id] : []);
  const initial = targets.map((agent) => ({ agent, ids: new Set(currentIds(agent)) }));

  function choice(sourceId: string) {
    if (draft && Object.hasOwn(draft.changes, sourceId)) return draft.changes[sourceId]!;
    const count = initial.filter((item) => item.ids.has(sourceId)).length;
    return count === 0 ? false : count === targets.length ? true : 'mixed';
  }

  const orderedIds = new Set([...accepted.flatMap((entry) => entry.id ? [entry.id] : []), ...Object.keys(draft?.changes ?? {})]);
  const availableIds = new Set(available.map((entry) => entry.id));
  const selected = [...orderedIds].filter((sourceId) => availableIds.has(sourceId) && choice(sourceId) === true);
  const mixed = available.some((s) => s.id && choice(s.id) === 'mixed');
  const sourceName = (sourceId: string) => available.find((s) => s.id === sourceId)?.name ?? sourceId;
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
    const clearing = selected.length === 0 && accepted.length > 0;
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
      const nextReceipt = await readJson<Schemas['MCPOperation']>(await authedFetch(path, { ...options, body: JSON.stringify({ ...request, confirmation }) }));
      setReceipt(nextReceipt);
      setDraft({ target, changes: {} });
      const opId = nextReceipt.id || `local-mcp-${Date.now()}`;
      const status =
        nextReceipt.status === 'completed'
          ? 'succeeded'
          : nextReceipt.status === 'partial'
            ? 'partial'
            : nextReceipt.status === 'unknown'
              ? 'unknown'
              : undefined;
      if (status && nextReceipt.id) {
        reportedTerminalRef.current = `${nextReceipt.id}:${nextReceipt.status}`;
      } else {
        reportedTerminalRef.current = null;
      }
      if (feedback) {
        const label = clearing ? '清空托管 MCP' : 'MCP 配置';
        feedback.report({
          kind: 'mcp',
          workerId: id,
          workerName,
          operationId: opId,
          label,
          outcome: status
            ? {
                status,
                reason: mcpOutcomeReason(nextReceipt, clearing),
              }
            : undefined,
          onReread: nextReceipt.id && status === 'unknown' ? makeReread(nextReceipt.id, label, clearing) : undefined,
        });
      } else {
        if (nextReceipt.status === 'completed') toast.success(clearing ? '已清空托管 MCP' : '已应用 MCP');
        else if (nextReceipt.status === 'partial' || nextReceipt.status === 'unknown') toast.warning('MCP 应用结果待确认');
        else toast.info(clearing ? '已提交清空托管 MCP 请求' : '已提交 MCP 应用请求');
      }
    } catch (err) {
      if (!feedback) setError(err);
      const nextUncertain = submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408);
      if (submitting) setUncertain(nextUncertain);
      if (feedback) {
        feedback.report({
          kind: 'mcp',
          workerId: id,
          workerName,
          operationId: `local-mcp-err-${Date.now()}`,
          label: clearing ? '清空托管 MCP' : 'MCP 配置',
          outcome: {
            status: nextUncertain ? 'unknown' : 'failed',
            reason: err instanceof Error ? err.message : nextUncertain ? 'MCP 应用结果未确认，请刷新核实。' : '应用 MCP 失败。',
          },
        });
      } else {
        if (nextUncertain) toast.warning('MCP 应用结果未确认，请刷新核实');
        else toast.error(err instanceof Error ? err.message : '应用 MCP 失败');
      }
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
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-small"
            aria-label="刷新 MCP 状态"
            title="刷新 MCP 状态"
            disabled={busy || state.isFetching || sources.isFetching || native.isFetching}
            onClick={async () => {
              const [latest] = await Promise.all([state.refetch(), sources.refetch(), running ? native.refetch() : null]);
              if (latest.isSuccess) setUncertain(false);
            }}
          >
            <Icon name="refresh" size={14} className={state.isFetching || sources.isFetching || native.isFetching ? 'spin' : undefined} />
          </button>
        </div>
      </div>
      <ErrorBanner error={state.error ?? sources.error ?? error} />
      {sources.isPending || state.isPending ? (
        <Loading />
      ) : (sources.isError && !sources.data) || (state.isError && !state.data) ? null : installed.length === 0 ? (
        <p className="muted">没有可配置的 Agent</p>
      ) : (
        <>
          <div className="page-toolbar">
            <div className="toolbar-group">
              <SelectMenu
                ariaLabel="MCP 目标 Agent"
                value={target === 'both' ? '' : target}
                disabled={disabled}
                options={[{ value: '', label: '全部 Agent' }, ...installed.map((agent) => ({ value: agent, label: AGENT_LABELS[agent] }))]}
                onChange={(value) => {
                  if (value === '') selectTarget('both');
                  else if (value === 'codex' || value === 'omp') selectTarget(value);
                }}
              />
              <SearchInput value={keyword} onChange={setKeyword} placeholder="搜索 MCP 配置" ariaLabel="搜索 MCP 配置" />
            </div>
          </div>
          <ErrorBanner error={native.error} />
          {running && native.isPending ? (
            <Loading />
          ) : native.data ? (
            <>
              {unconfirmedNativeAgents.length ? (
                <div>
                  <span className="badge badge-warn">
                    <span className="badge-dot" aria-hidden="true" />
                    {unconfirmedNativeAgents.map((agent) => AGENT_LABELS[agent]).join(' / ')} · MCP 清单未确认
                  </span>
                </div>
              ) : null}
              {nativeEntries.length ? (
                <div className="stack-sm bounded-card-list" role="group" aria-label="现有 MCP 配置">
                  {nativeEntries.map(({ agent, entry }) => {
                    const name = available.find((source) => source.id === entry.name)?.name ?? entry.name;
                    const status = entry.state === 'missing' ? '缺失' : entry.source === 'native' ? null : entry.state === 'current' ? '与接受快照一致' : '与接受快照不同';
                    return (
                      <button
                        type="button"
                        key={`${agent}:${entry.name}`}
                        className="selection-card"
                        style={{ alignItems: 'center', justifyContent: 'space-between', width: '100%' }}
                        aria-haspopup="dialog"
                        onClick={() => setDetail({ agent, entry })}
                      >
                        <span className="stack-sm" style={{ gap: 2, minWidth: 0 }}>
                          <strong>{name}</strong>
                          <span className="muted small">
                            {AGENT_LABELS[agent]} · {nativeSourceLabel(entry)}{status ? ` · ${status}` : ''}
                          </span>
                        </span>
                        <Icon name="arrow-right" size={14} />
                      </button>
                    );
                  })}
                </div>
              ) : !unconfirmedNativeAgents.length ? (
                <EmptyState icon="mcp" compact>
                  <h3>暂无 MCP</h3>
                </EmptyState>
              ) : null}
            </>
          ) : null}
          {visible.length > 0 ? (
            <div className="stack-sm bounded-card-list" role="group" aria-label="选择 MCP">
              {visible.map((source) => {
                const checked = source.id ? choice(source.id) : false;
                return (
                  <button
                    type="button"
                    key={source.id}
                    className={`selection-card${checked === true ? ' selected' : ''}`}
                    style={{ alignItems: 'center', justifyContent: 'space-between', width: '100%' }}
                    aria-label={source.name}
                    aria-pressed={checked}
                    disabled={disabled || !source.id}
                    onClick={() => {
                      if (!source.id) return;
                      setDraft({ target, changes: { ...draft?.changes, [source.id]: checked !== true } });
                    }}
                  >
                    <span className="stack-sm" style={{ gap: 2, minWidth: 0 }}>
                      <strong>{source.name}</strong>
                      <span className="muted small">
                        {isPublicMCP(source.id) ? '团队共享 · ' : ''}
                        {source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'} · v{source.revision}
                        {source.enabled ? '' : ' · 停用'}
                      </span>
                    </span>
                    <span className={checked === true ? 'chip chip-signal' : checked === 'mixed' ? 'badge badge-warn' : 'muted small'}>
                      {checked === 'mixed' ? '部分已选' : checked ? <><Icon name="check" size={12} /> 已选择</> : '选择'}
                    </span>
                  </button>
                );
              })}
            </div>
          ) : available.length > 0 ? (
            <div className="row">
              <span className="muted small">没有匹配的 MCP</span>
              {needle ? <button type="button" className="btn btn-small" onClick={() => setKeyword('')}>清空搜索</button> : null}
            </div>
          ) : null}
          {targets.length > 1 ? (
            <div className="stack-sm" aria-label="各 Agent 的变更">
              {initial.map(({ agent, ids }) => {
                const add = selected.filter((sourceId) => !ids.has(sourceId));
                const remove = [...ids].filter((sourceId) => choice(sourceId) === false || !availableIds.has(sourceId));
                return add.length || remove.length ? (
                  <div className="card-subtle row small" key={agent}>
                    <strong>{AGENT_LABELS[agent]}</strong>
                    {add.length > 0 ? <span>新增：{add.map(sourceName).join('、')}</span> : null}
                    {remove.length > 0 ? <span>移除：{remove.map(sourceName).join('、')}</span> : null}
                  </div>
                ) : null;
              })}
            </div>
          ) : null}
          <div className="row">
            <button
              type="button"
              className={selected.length === 0 && accepted.length > 0 && !mixed ? 'btn btn-danger' : 'btn btn-primary'}
              disabled={disabled || uncertain || mixed || targets.length === 0 || (selected.length === 0 && accepted.length === 0)}
              onClick={() => void apply()}
            >
              {busy ? '提交中…' : readingReceipt || inFlight ? '已受理，处理中…' : !mixed && selected.length === 0 && accepted.length > 0 ? '清空托管 MCP' : '应用 MCP'}
            </button>
          </div>
          {!feedback && (uncertain || receipt) ? (
            <div className="card-subtle stack-sm" role="status" aria-label="本次应用结果">
              <div className="row">
                <span className="muted small">本次应用</span>
                {currentOperation ? (
                  readingReceipt ? (
                    <span className="small">已受理，正在回读…</span>
                  ) : currentOperation.status === 'partial' ? (
                    <span className="badge badge-warn">部分结果待核实</span>
                  ) : (
                    <StatusBadge value={currentOperation.status} />
                  )
                ) : (
                  <span className="muted small">结果未知。请回读 MCP 状态核实。</span>
                )}
              </div>
              {currentOperation ? (
                <>
                  {currentOperation.agents.map((agent) => (
                    <div className="row small" key={agent}>
                      <strong>{AGENT_LABELS[agent]}</strong>
                      <span>文件交付 <StatusBadge value={currentOperation.delivery[agent] ?? 'unknown'} /></span>
                      {currentOperation.reload && !readingReceipt && !inFlight && currentOperation.delivery[agent] !== 'failed' ? (
                        <span className="muted">{mcpRefreshSummary(currentOperation.native?.[agent])}</span>
                      ) : null}
                    </div>
                  ))}
                  <div className="row small">
                    <span>连接 <StatusBadge value={currentOperation.connection} /></span>
                    <span>注册 <StatusBadge value={currentOperation.registration} /></span>
                    <span>原生采用 <StatusBadge value={currentOperation.adoption} /></span>
                  </div>
                </>
              ) : null}
            </div>
          ) : null}
        </>
      )}
      {detail ? (
        <Dialog title="MCP 原生配置" onDismiss={() => setDetail(null)}>
          <div className="stack">
            <div className="kv-grid">
              <Field label="Agent">{AGENT_LABELS[detail.agent]}</Field>
              <Field label="来源">{nativeSourceLabel(detail.entry)}{detail.entry.source === 'native' ? ' · 只读' : ''}</Field>
              <div style={{ gridColumn: '1 / -1' }}>
                <Field label="名称"><span className="mono">{detail.entry.name}</span></Field>
              </div>
              <Field label="配置格式">{detail.entry.supported ? detail.entry.config?.transport : '未支持'}</Field>
              <Field label="连接">未知</Field>
            </div>
            {detail.entry.config ? (
              <Disclosure variant="inline" title="原生配置">
                <pre className="code-block">{JSON.stringify(detail.entry.config, null, 2)}</pre>
              </Disclosure>
            ) : null}
            <div className="dialog-actions">
              <button type="button" className="btn" onClick={() => setDetail(null)}>关闭</button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </section>
  );
}

function mcpOutcomeReason(op: Schemas['MCPOperation'], clearing: boolean): string {
  const agentNotes = op.agents
    .map((agent) => {
      if (op.delivery[agent] === 'failed') return `${AGENT_LABELS[agent]} 文件交付失败`;
      if (op.reload && op.native?.[agent]) return `${AGENT_LABELS[agent]}：${mcpRefreshSummary(op.native[agent])}`;
      return '';
    })
    .filter(Boolean);
  if (agentNotes.length > 0) return agentNotes.join(' ');
  if (op.status === 'completed') {
    return clearing ? '已清空目标 Agent 的托管 MCP。' : '已同步所选 MCP 配置。';
  }
  return 'MCP 应用结果待核实，请刷新确认。';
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
