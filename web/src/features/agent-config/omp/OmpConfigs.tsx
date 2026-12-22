// OMP 配置列表。配置是 config.yml/models.yml 的内容真源：保存不广播；
// 容器需要显式“应用并重载”。被容器（含 released）引用的配置禁止删除。
import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from 'react-router-dom';
import { ApiError, withNetworkGuard } from '@/api/client';
import type { OmpConfigProfile } from './api';
import { deleteOmpConfig, listOmpConfigs } from './api';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell } from '@/components/Layout';
import { ConfirmDialog } from '@/components/Overlay';
import { AGENT_CONFIG_PATHS, AgentConfigTabs } from '@/features/agent-config/AgentConfigTabs';
import OmpInjectDialog from './OmpInjectDialog';

const KEY = { configs: ['omp', 'configs'] as const };

export default function OmpConfigs() {
  const queryClient = useQueryClient();
  const go = useNavigate();
  const toast = useToast();
  const [keyword, setKeyword] = useState('');
  const [confirmDelete, setConfirmDelete] = useState<OmpConfigProfile | null>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [injecting, setInjecting] = useState<OmpConfigProfile | null>(null);

  const configsQuery = useQuery({
    queryKey: KEY.configs,
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
  });

  const configs = configsQuery.data ?? [];
  const needle = keyword.trim().toLowerCase();
  const visible =
    needle === ''
      ? configs
      : configs.filter((config) => `${config.name} ${config.id}`.toLowerCase().includes(needle));
  const inUse = deleteError instanceof ApiError && deleteError.code === 'CONFIG_IN_USE';

  async function handleDelete(config: OmpConfigProfile) {
    if (deletingId !== null) return;
    setDeletingId(config.id);
    setDeleteError(null);
    try {
      await withNetworkGuard(() => deleteOmpConfig(config.id));
      setConfirmDelete(null);
      toast.success('已删除 OMP 配置');
      void queryClient.invalidateQueries({ queryKey: KEY.configs });
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingId(null);
    }
  }

  return (
    <PageShell>
      <PageHeader
        title="原生 Agent 配置"
        subtitle="管理 Codex 可选模型目录与 OMP 配置文件，新建环境或运行中均可切换生效。"
        actions={
          <>
            <button
              type="button"
              className="btn btn-ghost btn-icon-only btn-refresh"
              aria-label="刷新 OMP 配置"
              title="刷新 OMP 配置"
              onClick={() => void configsQuery.refetch()}
              disabled={configsQuery.isFetching}
            >
              <Icon name="refresh" size={14} className={configsQuery.isFetching ? 'spin' : undefined} />
            </button>
            {configs.length > 0 ? (
              <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.ompNew)}>
                <Icon name="plus" size={15} /> 新建配置
              </button>
            ) : null}
          </>
        }
      />
      <AgentConfigTabs active="omp" />

      {configs.length > 0 || keyword.trim() !== '' ? (
        <div className="page-toolbar">
          <SearchInput
            value={keyword}
            onChange={setKeyword}
            placeholder="搜索名称或 ID"
            ariaLabel="搜索 OMP 配置"
          />
        </div>
      ) : null}

      <ErrorBanner error={configsQuery.error} />

      {configsQuery.isPending ? (
        <Loading label="正在读取 OMP 配置…" />
      ) : configsQuery.isError && !configsQuery.data ? null : visible.length === 0 ? (
        <EmptyState icon={configs.length === 0 ? 'settings' : 'search'}>
          <h3>{configs.length === 0 ? '暂无 OMP 配置' : '没有匹配的配置'}</h3>
          {configs.length === 0 ? (
            <>
              <p>管理 OMP 原生 config.yml 与 models.yml，支持直接导入本地文件。</p>
              <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.ompNew)}>
                <Icon name="plus" size={14} /> 新建配置
              </button>
            </>
          ) : (
            <button type="button" className="btn" onClick={() => setKeyword('')}>
              清空搜索
            </button>
          )}
        </EmptyState>
      ) : (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>版本</th>
                <th>更新时间</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((config) => (
                <tr key={config.id}>
                  <td>
                    <button
                      type="button"
                      className="table-primary-btn"
                      onClick={() => go(AGENT_CONFIG_PATHS.ompConfig(config.id))}
                    >
                      <span className="table-primary-title" style={{ fontWeight: 'var(--weight-medium)' }}>
                        {config.name}
                      </span>
                      <span className="mono muted small">{config.id}</span>
                    </button>
                  </td>
                  <td>
                    <span className="chip mono">v{config.version}</span>
                  </td>
                  <td className="muted small">
                    {config.updatedAt && !Number.isNaN(Date.parse(config.updatedAt))
                      ? new Date(config.updatedAt).toLocaleString()
                      : '—'}
                  </td>
                  <td className="col-actions">
                    <div className="table-actions">
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => setInjecting(config)}
                      >
                        <Icon name="upload" size={14} /> 应用
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => go(AGENT_CONFIG_PATHS.ompConfig(config.id))}
                      >
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <ActionButton
                        icon="trash"
                        label="删除"
                        busyLabel="删除中…"
                        title={`删除配置 ${config.id}`}
                        ariaLabel={`删除配置 ${config.id}`}
                        disabled={deletingId !== null}
                        busy={deletingId === config.id}
                        onClick={() => {
                          setDeleteError(null);
                          setConfirmDelete(config);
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

      {injecting !== null ? (
        <OmpInjectDialog profile={injecting} onCancel={() => setInjecting(null)} />
      ) : null}
      {confirmDelete !== null ? (
        <ConfirmDialog
          title={`删除 OMP 配置「${confirmDelete.name}」？`}
          description="删除后将永久移除该配置及保存的凭据，无法恢复；被容器（含已释放实例）应用的配置无法删除。"
          tone="danger"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          busy={deletingId === confirmDelete.id}
          error={inUse ? null : deleteError}
          onConfirm={() => handleDelete(confirmDelete)}
          onCancel={() => {
            if (deletingId === null) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
        >
          {inUse ? (
            <div className="banner banner-warning" role="alert">
              <Icon name="alert" size={16} />
              <div className="banner-body">
                该配置仍被容器（含已释放实例）应用。请先给这些实例应用其他配置。
              </div>
            </div>
          ) : null}
        </ConfirmDialog>
      ) : null}
    </PageShell>
  );
}
