// OMP 配置列表。配置是 config.yml/models.yml 的内容真源：保存不广播；
// 容器需要显式“应用并重载”。被容器（含 released）引用的配置禁止删除。
import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError, withNetworkGuard } from '../../api/client';
import type { OmpConfigProfile } from './agentconfig/api';
import { deleteOmpConfig, listOmpConfigs } from './agentconfig/api';
import { useNavigate } from 'react-router-dom';
import { Dialog, EmptyState, ErrorBanner, Icon, InfoBanner, Loading } from '../../shared/ui';
import { AGENT_CONFIG_PATHS, AgentConfigTabs } from './AgentConfigTabs';
import OmpInjectDialog from './OmpInjectDialog';
import './config-pages.css';

const KEY = { configs: ['omp', 'configs'] as const };

export default function OmpConfigs() {
  const queryClient = useQueryClient();
  const go = useNavigate();
  const [keyword, setKeyword] = useState('');
  const [notice, setNotice] = useState<string | null>(null);
  const [deleting, setDeleting] = useState<OmpConfigProfile | null>(null);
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

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <h2>Agent 配置</h2>
        </div>
        {configs.length > 0 || !configsQuery.isSuccess ? (
          <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.ompNew)}>
            <Icon name="plus" size={15} /> 新建配置
          </button>
        ) : null}
      </div>
      <AgentConfigTabs active="omp" />

      <div className="toolbar">
        <label className="search-field">
          <Icon name="search" size={15} />
          <input
            value={keyword}
            onChange={(event) => setKeyword(event.target.value)}
            placeholder="搜索名称或 ID"
            aria-label="搜索 OMP 配置"
          />
        </label>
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
      </div>

      <ErrorBanner error={configsQuery.error} />
      {notice !== null ? <InfoBanner title={notice} /> : null}

      {configsQuery.isPending ? (
        <Loading label="正在读取 OMP 配置…" />
      ) : configsQuery.isError && !configsQuery.data ? null : visible.length === 0 ? (
        <EmptyState icon={configs.length === 0 ? 'settings' : 'search'}>
          <strong>{configs.length === 0 ? '暂无 OMP 配置' : '没有匹配的配置'}</strong>
          <p>
            {configs.length === 0 ? '准备 OMP 所需的模型与运行设置，按需应用到环境。' : '试试其他名称或 ID，找到需要的配置。'}
          </p>
          {configs.length === 0 ? (
            <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.ompNew)}>
              <Icon name="plus" /> 新建配置
            </button>
          ) : (
            <button type="button" className="btn" onClick={() => setKeyword('')}>
              清空搜索
            </button>
          )}
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>版本</th>
                <th>更新时间</th>
                <th aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((config) => (
                <tr key={config.id}>
                  <td>
                    <button
                      type="button"
                      className="config-name"
                      onClick={() => go(AGENT_CONFIG_PATHS.ompConfig(config.id))}
                    >
                      <span className="resource-name">{config.name}</span>
                      <span className="resource-id mono">{config.id}</span>
                    </button>
                  </td>
                  <td className="mono">v{config.version}</td>
                  <td className="muted">{new Date(config.updatedAt).toLocaleString()}</td>
                  <td className="table-actions">
                    <div className="row">
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => go(AGENT_CONFIG_PATHS.ompConfig(config.id))}
                      >
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => setInjecting(config)}
                      >
                        <Icon name="upload" size={14} /> 应用
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small config-danger"
                        title={`删除配置 ${config.id}`}
                        aria-label={`删除配置 ${config.id}`}
                        onClick={() => setDeleting(config)}
                      >
                        <Icon name="trash" size={14} /> 删除
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {visible.length > 0 ? (
        <p className="list-summary">
          本页 {visible.length} 个配置{needle ? ` · 共 ${configs.length} 个` : ''}
        </p>
      ) : null}

      {injecting !== null ? (
        <OmpInjectDialog profile={injecting} onCancel={() => setInjecting(null)} />
      ) : null}
      {deleting !== null ? (
        <DeleteOmpConfigDialog
          profile={deleting}
          onCancel={() => setDeleting(null)}
          onDeleted={(message) => {
            setDeleting(null);
            setNotice(message);
            void queryClient.invalidateQueries({ queryKey: KEY.configs });
          }}
        />
      ) : null}
    </div>
  );
}

function DeleteOmpConfigDialog({
  profile,
  onCancel,
  onDeleted,
}: {
  profile: OmpConfigProfile;
  onCancel: () => void;
  onDeleted: (message: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const inUse = error instanceof ApiError && error.code === 'CONFIG_IN_USE';

  async function onDelete() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      await withNetworkGuard(() => deleteOmpConfig(profile.id));
      onDeleted(`已删除 OMP 配置「${profile.name}」`);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title={`删除 · ${profile.name}`} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <p>删除后不可恢复。仍被环境引用时无法删除。</p>
        {inUse ? (
          <div className="banner banner-warning" role="alert">
            该配置仍被容器（含已释放实例）应用。请先给这些实例应用其他配置。
          </div>
        ) : null}
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-danger" onClick={() => void onDelete()} disabled={busy}>
            {busy ? '删除中…' : '确认删除'}
          </button>
          <button type="button" className="btn btn-ghost" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}
