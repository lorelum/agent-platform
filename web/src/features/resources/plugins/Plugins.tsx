import { useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { useQueries, useQuery } from '@tanstack/react-query';
import { queryKeys } from '@/api/queryKeys';
import { listResidentAgents } from '@/features/runtime-assets/api';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { addPluginSource, deletePluginEntry, listPluginSources } from './api';
import type { Agent, PluginEntry, PluginSource } from './api';
import { PluginApplyDialog } from './PluginPanel';
import { PublicCopyUpdate, ResourceWorkspace, SharedRecommendations } from '@/features/resources/ResourceLibrary';
import { PluginDetailDialog } from '@/features/resources/ResourceDialogs';

export default function Plugins() {
  const toast = useToast();
  const [params, setParams] = useSearchParams();
  const view = params.get('view');
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
  });
  const pluginAgents = (residentAgentsQuery.data ?? []).filter((item) => item.capabilities.plugins);
  const paramAgent = params.get('agent') ?? '';
  const agent: Agent | '' = pluginAgents.find((item) => item.id === paramAgent)?.id ?? '';
  const sources = useQueries({
    queries: pluginAgents.map((item) => ({
      queryKey: ['plugin-sources', item.id],
      queryFn: () => listPluginSources(item.id),
      enabled: view !== 'shared',
    })),
  });
  const [addingAgent, setAddingAgent] = useState<Agent>('codex');
  const effectiveAddingAgent = pluginAgents.find((item) => item.id === addingAgent)?.id ?? pluginAgents[0]?.id;
  const [keyword, setKeyword] = useState('');
  const [adding, setAdding] = useState(false);
  const [url, setURL] = useState('');
  const [detail, setDetail] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [deletingKey, setDeletingKey] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [applying, setApplying] = useState<{ source: PluginSource; plugin: PluginEntry } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const writing = useRef(false);
  const items = sources.flatMap((query) => query.data?.items ?? []);
  const loading = residentAgentsQuery.isPending || sources.some((query) => query.isPending);
  const fetching = residentAgentsQuery.isFetching || sources.some((query) => query.isFetching);
  const sourceError = residentAgentsQuery.error ?? sources.find((query) => query.error)?.error;
  const needle = keyword.trim().toLowerCase();
  const rows = items.flatMap((source) => (source.plugins ?? []).map((plugin) => ({ source, plugin })));
  const visible = rows.filter(({ source, plugin }) => (!agent || source.agent === agent) && `${source.name} ${plugin.name} ${plugin.id}`.toLowerCase().includes(needle));

  function add() {
    setError(null);
    setURL('');
    setAdding(true);
  }

  async function mutate(action: () => Promise<unknown>, successMessage?: string) {
    if (writing.current) return;
    writing.current = true;
    setBusy(true);
    setError(null);
    try {
      await action();
      setAdding(false);
      setDetail(null);
      if (successMessage) toast.success(successMessage);
      await Promise.all(sources.map((query) => query.refetch()));
    } catch (err) {
      setError(err);
    } finally {
      writing.current = false;
      setBusy(false);
    }
  }

  async function remove(source: PluginSource, plugin: PluginEntry) {
    if (writing.current) return;
    const key = `${source.id}:${plugin.id}`;
    writing.current = true;
    setDeletingKey(key);
    setDeleteError(null);
    try {
      await deletePluginEntry(source, plugin);
      setConfirmDelete(null);
      toast.success(`已删除 Plugin「${plugin.name}」`);
      await Promise.all(sources.map((query) => query.refetch()));
    } catch (err) {
      setDeleteError(err);
    } finally {
      writing.current = false;
      setDeletingKey(null);
    }
  }

  const addAction = (
    <button type="button" className="btn btn-primary" onClick={add}>
      <Icon name="plus" size={15} />添加 Plugin
    </button>
  );

  return (
    <ResourceWorkspace kind="plugin" actions={rows.length ? addAction : null}>
      {rows.length > 0 || keyword.trim() !== '' || agent !== '' || Boolean(sourceError) ? (
        <div className="page-toolbar">
          <div className="toolbar-group">
            <SearchInput value={keyword} onChange={setKeyword} placeholder="搜索名称或 ID" ariaLabel="搜索 Plugin" />
            <SelectMenu
              ariaLabel="筛选 Agent"
              value={agent}
              disabled={busy}
              options={[
                { value: '', label: '全部 Agent' },
                ...pluginAgents.map((item) => ({ value: item.id, label: item.displayName })),
              ]}
              onChange={(value) =>
                setParams((current) => {
                  const next = new URLSearchParams(current);
                  if (value) next.set('agent', value);
                  else next.delete('agent');
                  return next;
                })
              }
            />
          </div>
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新 Plugin 列表"
            title="刷新 Plugin 列表"
            disabled={fetching || busy}
            onClick={() => {
              if (residentAgentsQuery.isError || !residentAgentsQuery.data) {
                void residentAgentsQuery.refetch();
                return;
              }
              sources.forEach((query) => { void query.refetch(); });
            }}
          >
            <Icon name="refresh" size={14} className={fetching ? 'spin' : undefined} />
          </button>
        </div>
      ) : null}
      <ErrorBanner error={sourceError ?? (!adding && !detail ? error : null)} />
      {loading ? (
        <Loading />
      ) : sourceError && !rows.length ? null : !visible.length ? (
        <div className="stack">
          <EmptyState icon={rows.length ? 'search' : 'package'}>
            <h3>{rows.length ? '没有匹配的 Plugin' : '暂无 Plugin'}</h3>
            {!rows.length ? <p>为 Codex / OMP 安装原生插件与 Hook 扩展。</p> : null}
            {rows.length ? (
              <button
                type="button"
                className="btn"
                onClick={() => {
                  setKeyword('');
                  setParams((current) => {
                    const next = new URLSearchParams(current);
                    next.delete('agent');
                    return next;
                  });
                }}
              >
                清空筛选
              </button>
            ) : addAction}
          </EmptyState>
          {!rows.length ? <SharedRecommendations kind="plugin" /> : null}
        </div>
      ) : (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>Agent</th>
                <th>来源</th>
                <th>库快照版本</th>
                <th>更新时间</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map(({ source, plugin }) => {
                const rowKey = `${source.id}:${plugin.id}`;
                return (
                  <tr key={rowKey}>
                    <td>
                      <div className="row" style={{ gap: 10 }}>
                        <span className="skill-icon-badge"><Icon name="package" size={16} /></span>
                        <button
                          type="button"
                          onClick={() => setDetail({ source, plugin })}
                          style={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: 2, padding: 0, border: 0, background: 'transparent', textAlign: 'left' }}
                        >
                          <strong>{plugin.name}</strong>
                          {plugin.id !== plugin.name ? <span className="muted small mono">{plugin.id}</span> : null}
                        </button>
                      </div>
                    </td>
                    <td><span className="chip">{source.agent === 'codex' ? 'Codex' : 'OMP'}</span></td>
                    <td className="muted small">{source.name}</td>
                    <td>{plugin.version ? <span className="chip mono">{plugin.version}</span> : <span className="muted">—</span>}</td>
                    <td className="muted small">
                      {source.updatedAt && !Number.isNaN(Date.parse(source.updatedAt))
                        ? new Date(source.updatedAt).toLocaleString()
                        : '—'}
                    </td>
                    <td className="col-actions">
                      <div className="table-actions">
                        <PublicCopyUpdate kind="plugin" id={source.id} name={plugin.name} copyStatus={source.publicCopyStatus} />
                        <button type="button" className="btn btn-ghost btn-small" onClick={() => setApplying({ source, plugin })}>
                          <Icon name="upload" size={14} />应用
                        </button>
                        <ActionButton
                          label="删除"
                          busyLabel="删除中…"
                          icon="trash"
                          ariaLabel={`删除 ${plugin.name}`}
                          busy={deletingKey === rowKey}
                          disabled={busy || deletingKey !== null}
                          onClick={() => {
                            setDeleteError(null);
                            setConfirmDelete({ source, plugin });
                          }}
                        />
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {adding ? (
        <Dialog title="添加 Plugin" onDismiss={() => { if (!writing.current) setAdding(false); }} dismissDisabled={busy}>
          <form
            className="stack"
            onSubmit={(event) => {
              event.preventDefault();
              if (!effectiveAddingAgent) return;
              void mutate(() => addPluginSource(effectiveAddingAgent, url.trim()), '已添加 Plugin 源');
            }}
          >
            <div className="form-field">
              <span className="field-label">Agent</span>
              <SelectMenu
                ariaLabel="Plugin 格式"
                value={effectiveAddingAgent ?? ''}
                disabled={busy || !pluginAgents.length}
                options={pluginAgents.map((item) => ({ value: item.id, label: item.displayName }))}
                onChange={(value) => {
                  const found = pluginAgents.find((item) => item.id === value);
                  if (found) setAddingAgent(found.id);
                }}
              />
            </div>
            <label className="form-field">
              <span>{effectiveAddingAgent === 'omp' ? '公开来源：GitHub / npm spec / HTTPS JSON 市场' : '公开 GitHub 市场仓库'}</span>
              <input
                required
                type="text"
                placeholder={effectiveAddingAgent === 'omp' ? 'npm:package@1.0.0 或 https://example.com/marketplace.json' : 'https://github.com/owner/repository.git'}
                value={url}
                disabled={busy || !effectiveAddingAgent}
                onChange={(event) => setURL(event.target.value)}
              />
            </label>
            <ErrorBanner error={error ?? residentAgentsQuery.error} />
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setAdding(false)}>取消</button>
              <button type="submit" className="btn btn-primary" disabled={busy || !effectiveAddingAgent || !url.trim()}>{busy ? '保存中…' : '添加'}</button>
            </div>
          </form>
        </Dialog>
      ) : null}
      {detail ? (
        <PluginDetailDialog
          source={detail.source}
          plugin={detail.plugin}
          onClose={() => { if (!writing.current) setDetail(null); }}
          busy={busy}
          error={error}
          actions={
            <>
              <button
                type="button"
                className="btn btn-ghost"
                disabled={busy}
                onClick={() => void mutate(
                  () => addPluginSource(detail.source.agent, detail.source.kind === 'npm' && typeof detail.plugin.source === 'object' && detail.plugin.source.version ? `${detail.source.url}@${detail.plugin.source.version}` : detail.source.url),
                  '已刷新库快照',
                )}
              >
                <Icon name="refresh" size={14} />刷新库快照
              </button>
              <button type="button" className="btn" disabled={busy} onClick={() => setDetail(null)}>关闭</button>
              <button type="button" className="btn btn-primary" disabled={busy} onClick={() => { setApplying(detail); setDetail(null); }}>
                <Icon name="plus" size={14} />应用
              </button>
            </>
          }
        />
      ) : null}
      {applying ? <PluginApplyDialog source={applying.source} plugin={applying.plugin} onClose={() => setApplying(null)} /> : null}
      {confirmDelete ? (
        <ConfirmDialog
          title={`删除 Plugin「${confirmDelete.plugin.name}」？`}
          description="将从插件库中移除该条目，已安装到环境的插件不受影响。"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          tone="danger"
          busy={deletingKey === `${confirmDelete.source.id}:${confirmDelete.plugin.id}`}
          error={deleteError}
          onCancel={() => {
            if (!deletingKey) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
          onConfirm={() => void remove(confirmDelete.source, confirmDelete.plugin)}
        />
      ) : null}
    </ResourceWorkspace>
  );
}
