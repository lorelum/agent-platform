import { useState } from 'react';
import type { FormEvent } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useSearchParams } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { ApiError, authedFetch, readJson } from '@/api/client';
import { useOptionalAssemblyFeedback } from '@/app/AssemblyFeedback';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { listMCPSources } from './api';
import { injectionTargets } from '@/api/containers';
import { queryKeys } from '@/api/queryKeys';
import { listResidentAgents } from '@/features/runtime-assets/api';
import { PublicCopyUpdate, PublicResult, ResourceWorkspace, SharedRecommendations } from '@/features/resources/ResourceLibrary';
import { MCPAgentChoices, MCPSourceDialog, type MCPAgent, type ValuePair } from '@/features/resources/ResourceDialogs';
import { useOperationStatus } from '@/features/resources/useInjectionProgress';

type Source = Schemas['MCPSource'];

export default function MCP() {
  const toast = useToast();
  const [params] = useSearchParams();
  const view = params.get('view');
  const sources = useQuery({ queryKey: ['mcp-sources'], queryFn: listMCPSources, enabled: view !== 'shared' });
  const [keyword, setKeyword] = useState('');
  const [editing, setEditing] = useState<Source | null>(null);
  const [env, setEnv] = useState<ValuePair[]>([]);
  const [headers, setHeaders] = useState<ValuePair[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<Source | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [applying, setApplying] = useState<Source | null>(null);
  const dismiss = () => {
    if (busy) return;
    setEditing(null);
    setEnv([]);
    setHeaders([]);
    setError(null);
  };
  const items = sources.data?.items ?? [];
  const needle = keyword.trim().toLowerCase();
  const visible = items.filter((source) => `${source.name} ${source.id}`.toLowerCase().includes(needle));

  function edit(source: Source) {
    setEditing({ ...source, args: [...(source.args ?? [])] });
    setEnv(Object.entries(source.env ?? {}).map(([key, value]) => ({ key, value })));
    setHeaders(Object.entries(source.headers ?? {}).map(([key, value]) => ({ key, value })));
    setError(null);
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
      const isEdit = !!editing.id;
      await readJson(await authedFetch(editing.id ? `/v1/mcp-sources/${editing.id}` : '/v1/mcp-sources', {
        method: editing.id ? 'PUT' : 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(value),
      }));
      setEditing(null);
      setEnv([]);
      setHeaders([]);
      toast.success(isEdit ? '已保存 MCP 源' : '已创建 MCP 源');
      await sources.refetch();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function remove(source: Source) {
    if (!source.id || busy || deletingId) return;
    setDeletingId(source.id);
    setDeleteError(null);
    try {
      const response = await authedFetch(`/v1/mcp-sources/${source.id}?revision=${source.revision}`, { method: 'DELETE' });
      if (!response.ok) await readJson(response);
      setConfirmDelete(null);
      toast.success('已删除 MCP 源');
      await sources.refetch();
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingId(null);
    }
  }

  const createAction = (
    <button type="button" className="btn btn-primary" onClick={create}>
      <Icon name="plus" size={15} />新建 MCP
    </button>
  );

  return (
    <ResourceWorkspace kind="mcp" actions={items.length ? createAction : null}>
      {items.length > 0 || keyword.trim() !== '' || Boolean(sources.error) ? (
        <div className="page-toolbar">
          <div className="toolbar-group">
            <SearchInput value={keyword} onChange={setKeyword} placeholder="搜索名称或 ID" ariaLabel="搜索 MCP" />
          </div>
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新 MCP"
            title="刷新 MCP"
            disabled={sources.isFetching}
            onClick={() => void sources.refetch()}
          >
            <Icon name="refresh" size={14} className={sources.isFetching ? 'spin' : undefined} />
          </button>
        </div>
      ) : null}
      <ErrorBanner error={sources.error ?? (!editing ? error : null)} />
      {sources.isPending ? (
        <Loading />
      ) : sources.isError && !sources.data ? null : visible.length === 0 ? (
        <div className="stack">
          <EmptyState icon={items.length === 0 ? 'mcp' : 'search'}>
            <h3>{items.length === 0 ? '暂无 MCP' : '没有匹配的 MCP'}</h3>
            {items.length === 0 ? <p>给 Agent 接入外部工具、代码库与数据源。</p> : null}
            {!items.length ? createAction : <button type="button" className="btn" onClick={() => setKeyword('')}>清空搜索</button>}
          </EmptyState>
          {items.length === 0 ? <SharedRecommendations kind="mcp" /> : null}
        </div>
      ) : (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>连接方式</th>
                <th>状态</th>
                <th>版本</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((source) => (
                <tr key={source.id}>
                  <td>
                    <button
                      type="button"
                      className="table-primary-btn"
                      onClick={() => edit(source)}
                    >
                      <strong>{source.name}</strong>
                      <span className="muted small mono">{source.id}</span>
                    </button>
                  </td>
                  <td>
                    <span className="chip">{source.transport === 'stdio' ? 'stdio' : 'Streamable HTTP'}</span>
                  </td>
                  <td>
                    <span className={`badge ${source.enabled ? 'badge-ok' : 'badge-neutral'}`}>
                      <span className="badge-dot" aria-hidden="true" />
                      {source.enabled ? '启用' : '停用'}
                    </span>
                  </td>
                  <td className="mono muted">v{source.revision}</td>
                  <td className="col-actions">
                    <div className="table-actions">
                      {source.id ? <PublicCopyUpdate kind="mcp" id={source.id} name={source.name} copyStatus={source.publicCopyStatus} /> : null}
                      <button type="button" className="btn btn-ghost btn-small" onClick={() => setApplying(source)}>
                        <Icon name="upload" size={14} /> 应用
                      </button>
                      <button type="button" className="btn btn-ghost btn-small" onClick={() => edit(source)}>
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <ActionButton
                        label="删除"
                        busyLabel="删除中…"
                        icon="trash"
                        ariaLabel={`删除 MCP ${source.name}`}
                        busy={deletingId === source.id}
                        disabled={busy || deletingId !== null}
                        onClick={() => {
                          setDeleteError(null);
                          setConfirmDelete(source);
                        }}
                      />
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {editing ? (
        <MCPSourceDialog
          source={editing}
          env={env}
          headers={headers}
          onChange={setEditing}
          onEnvChange={setEnv}
          onHeadersChange={setHeaders}
          onSubmit={save}
          onClose={dismiss}
          busy={busy}
          error={error}
        />
      ) : null}
      {applying?.id ? (
        <ApplyMCPDialog
          sourceId={applying.id}
          name={applying.name}
          enabled={applying.enabled}
          onClose={() => setApplying(null)}
        />
      ) : null}
      {confirmDelete ? (
        <ConfirmDialog
          title={`删除 MCP「${confirmDelete.name}」？`}
          description="删除后无法恢复，已同步到环境的配置不会自动移除。"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          tone="danger"
          busy={deletingId === confirmDelete.id}
          error={deleteError}
          onCancel={() => {
            if (!deletingId) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
          onConfirm={() => void remove(confirmDelete)}
        />
      ) : null}
    </ResourceWorkspace>
  );
}

function ApplyMCPDialog({ sourceId, name, enabled, onClose }: {
  sourceId: string;
  name: string;
  enabled: boolean;
  onClose: () => void;
}) {
  const toast = useToast();
  const feedback = useOptionalAssemblyFeedback();
  const environments = useQuery(injectionTargets);
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
  });
  const supportedMCPAgents = (residentAgentsQuery.data ?? [])
    .filter((item) => item.capabilities.mcp)
    .map((item) => item.id);
  const [worker, setWorker] = useState('');
  const [checked, setChecked] = useState<MCPAgent[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [receipt, setReceipt] = useState<{ value: Schemas['PublicApplyResult']; startedAt: number } | null>(null);
  const loadingTargets = environments.isPending || residentAgentsQuery.isPending;
  const targetsError = residentAgentsQuery.error ?? environments.error;
  const targets =
    residentAgentsQuery.isSuccess && environments.data
      ? environments.data.filter(
          (item) => item.status === 'running' && item.agents?.some((value) => supportedMCPAgents.some((id) => id === value)),
        )
      : [];
  const targetWorker = targets.find((item) => item.id === worker);
  const agents = supportedMCPAgents.filter((value) => targetWorker?.agents?.includes(value));
  const selected = agents.length === 1 ? agents : agents.filter((value) => checked.includes(value));
  const trackedByFeedback = Boolean(
    feedback &&
      receipt?.value.id &&
      ['accepted', 'dispatched', 'unknown'].includes(receipt.value.status),
  );
  const outcome = useOperationStatus(
    worker,
    trackedByFeedback ? null : 'mcp',
    receipt?.value ?? null,
    receipt?.startedAt ?? 0,
  );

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
      const startedAt = Date.now();
      setReceipt({ value, startedAt });
      if (feedback) {
        if (value.id && ['accepted', 'dispatched', 'unknown'].includes(value.status)) {
          feedback.track({
            kind: 'mcp',
            workerId: worker,
            workerName: targetWorker?.name ?? worker,
            operationId: value.id,
            label: `应用 MCP「${name}」`,
          });
        } else {
          const mapped =
            value.status === 'completed'
              ? 'succeeded'
              : value.status === 'partial'
                ? 'partial'
                : 'unknown';
          feedback.report({
            kind: 'mcp',
            workerId: worker,
            workerName: targetWorker?.name ?? worker,
            operationId: value.id || `local-mcp-lib-${startedAt}`,
            label: `应用 MCP「${name}」`,
            outcome: {
              status: mapped,
              reason:
                value.reason ||
                (mapped === 'succeeded' ? `已同步 MCP「${name}」。` : 'MCP 应用结果待核实。'),
            },
          });
        }
      } else {
        if (value.status === 'completed') toast.success(`已应用 MCP「${name}」`);
        else if (value.status === 'partial' || value.status === 'unknown') toast.warning('MCP 应用结果待确认');
        else toast.info(`已提交 MCP「${name}」应用请求`);
      }
    } catch (err) {
      setError(err);
      if (submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408)) {
        const startedAt = Date.now();
        setReceipt({ value: { status: 'unknown', reason: '提交结果未确认，请先查看环境状态' }, startedAt });
        if (feedback) {
          feedback.report({
            kind: 'mcp',
            workerId: worker,
            workerName: targetWorker?.name ?? worker,
            operationId: `local-mcp-lib-${startedAt}`,
            label: `应用 MCP「${name}」`,
            outcome: {
              status: 'unknown',
              reason: '提交结果未确认，请先查看环境状态',
            },
          });
        } else {
          toast.warning('提交结果未确认，请先查看环境状态');
        }
      } else {
        if (!feedback) toast.error(err instanceof Error ? err.message : '应用 MCP 失败');
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title={`应用 MCP · ${name}`} size="compact" onDismiss={onClose} dismissDisabled={busy}>
      <div className="stack">
        {outcome ? (
          <PublicResult result={outcome} />
        ) : (
          <>
            <div className="form-field">
              <span className="field-label">目标环境</span>
              <SelectMenu
                ariaLabel="MCP 应用目标环境"
                value={worker}
                onChange={(value) => { setWorker(value); setChecked([]); setError(null); }}
                disabled={busy || loadingTargets || Boolean(targetsError) || !targets.length}
                searchable
                placeholder={
                  loadingTargets
                    ? '加载环境…'
                    : targetsError
                      ? '加载失败，请重试'
                      : targets.length
                        ? '选择运行中的环境'
                        : '暂无可用环境'
                }
                options={targets.map((item) => ({ value: item.id, label: item.name }))}
              />
            </div>
            <MCPAgentChoices agents={agents} selected={selected} onChange={(value) => { setChecked(value); setError(null); }} disabled={busy} />
            {!enabled ? <p className="muted small">将写入停用配置，不会启用此 MCP。</p> : null}
          </>
        )}
        <ErrorBanner error={error ?? targetsError} />
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={onClose} disabled={busy}>{outcome ? '关闭' : '取消'}</button>
          {!outcome && residentAgentsQuery.isError ? (
            <button type="button" className="btn" disabled={busy || residentAgentsQuery.isFetching} onClick={() => void residentAgentsQuery.refetch()}>
              重试加载
            </button>
          ) : null}
          {outcome ? (
            <>
              <Link className="btn" to={`/environments/${encodeURIComponent(worker)}?tab=resources&resource=mcp`}>查看环境</Link>
              {outcome.status === 'unknown' && receipt?.value.id && ['accepted', 'dispatched'].includes(receipt.value.status) ? (
                <button type="button" className="btn" onClick={() => setReceipt({ ...receipt, startedAt: Date.now() })}>
                  回读本次操作
                </button>
              ) : null}
            </>
          ) : (
            <button type="button" className="btn btn-primary" disabled={busy || !selected.length} onClick={() => void apply()}>
              <Icon name="upload" size={14} />{busy ? '提交中…' : '确认应用'}
            </button>
          )}
        </div>
      </div>
    </Dialog>
  );
}
