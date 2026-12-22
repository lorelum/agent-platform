import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell } from '@/components/Layout';
import { ConfirmDialog } from '@/components/Overlay';
import { AGENT_CONFIG_PATHS, AgentConfigTabs } from '@/features/agent-config/AgentConfigTabs';
import { providedBindings as gatewayUpstreams } from '@/features/agent-config/provided-models';
import { createDefaultCodexCatalog, deleteProfile, listProfiles } from './api';
import { ActivateDialog } from './CatalogActivateDialog';
import { entriesOf } from './catalog-model';

type CatalogProfile = Schemas['CatalogProfile'];

const PROFILES_KEY = queryKeys.agentConfig.catalogProfiles('codex');
const UPSTREAMS_KEY = queryKeys.agentConfig.providedBindings('responses');

/** codex 框架 data 为 entries 容器；其它框架为任意对象（形状规则见 ../catalog.ts）。 */
function entryCount(profile: CatalogProfile): number | string {
  const entries = entriesOf(profile.data);
  return entries === null ? '—' : entries.length;
}

export default function CatalogList() {
  const queryClient = useQueryClient();
  const go = useNavigate();
  const toast = useToast();
  const [keyword, setKeyword] = useState('');
  const [confirmDelete, setConfirmDelete] = useState<CatalogProfile | null>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [activating, setActivating] = useState<CatalogProfile | null>(null);
  const [creatingDefault, setCreatingDefault] = useState(false);

  async function handleDeleteProfile(profile: CatalogProfile) {
    setDeletingId(profile.id);
    setDeleteError(null);
    try {
      // 204 成功；被容器引用时 409（契约：引用时拒绝删除）——ErrorBanner 呈现后端 message
      await withNetworkGuard(() => deleteProfile(profile.id));
      setConfirmDelete(null);
      toast.success('模型目录已删除');
      void queryClient.invalidateQueries({ queryKey: PROFILES_KEY });
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingId(null);
    }
  }

  const profilesQuery = useQuery({
    queryKey: PROFILES_KEY,
    queryFn: async () =>
      (await withNetworkGuard(listProfiles)).items.filter((profile) => profile.framework === 'codex'),
  });
  const upstreamsQuery = useQuery({
    queryKey: UPSTREAMS_KEY,
    queryFn: () => withNetworkGuard(gatewayUpstreams),
    staleTime: 15_000,
    enabled: activating !== null || (profilesQuery.isSuccess && (profilesQuery.data?.length ?? 0) === 0),
    retry: false,
  });

  const profiles = profilesQuery.data ?? [];
  const needle = keyword.trim().toLowerCase();
  const visible =
    needle === ''
      ? profiles
      : profiles.filter((profile) => `${profile.name} ${profile.id}`.toLowerCase().includes(needle));
  const activeAlias = upstreamsQuery.data?.activeAlias ?? null;

  async function handleCreateDefault() {
    if (!activeAlias || creatingDefault) return;
    setCreatingDefault(true);
    try {
      const created = await createDefaultCodexCatalog(activeAlias);
      await queryClient.invalidateQueries({ queryKey: PROFILES_KEY });
      toast.success(`已生成默认模型目录「${created.name}」`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '生成默认目录失败');
    } finally {
      setCreatingDefault(false);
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
              aria-label="刷新模型目录"
              title="刷新模型目录"
              onClick={() => void profilesQuery.refetch()}
              disabled={profilesQuery.isFetching}
            >
              <Icon name="refresh" size={14} className={profilesQuery.isFetching ? 'spin' : undefined} />
            </button>
            {profiles.length > 0 ? (
              <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.codexNew)}>
                <Icon name="plus" size={15} /> 新建目录
              </button>
            ) : null}
          </>
        }
      />
      <AgentConfigTabs active="codex" />

      {profiles.length > 0 || keyword.trim() !== '' ? (
        <div className="page-toolbar">
          <SearchInput
            value={keyword}
            onChange={setKeyword}
            placeholder="搜索名称或 ID"
            ariaLabel="搜索模型目录"
          />
        </div>
      ) : null}

      <ErrorBanner error={profilesQuery.error} />

      {profilesQuery.isPending ? (
        <Loading label="读取模型目录…" />
      ) : profilesQuery.isError && !profilesQuery.data ? null : visible.length === 0 ? (
        <EmptyState icon={profiles.length === 0 ? 'settings' : 'search'}>
          <h3>{profiles.length === 0 ? '暂无模型目录' : '没有匹配的目录'}</h3>
          {profiles.length === 0 ? (
            <>
              <p>
                {activeAlias
                  ? `已检测到平台网关上游「${activeAlias}」，可直接一键拉取可用模型生成目录，无需手动逐条填写。`
                  : '为 Codex 配置可选模型、上下文窗口与思考强度。'}
              </p>
              <div className="row" style={{ gap: 8 }}>
                {activeAlias ? (
                  <button
                    type="button"
                    className="btn btn-primary"
                    disabled={creatingDefault}
                    onClick={() => void handleCreateDefault()}
                  >
                    <Icon name={creatingDefault ? 'spinner' : 'plus'} size={14} className={creatingDefault ? 'spin' : undefined} />
                    {creatingDefault ? '生成中…' : '一键生成默认目录'}
                  </button>
                ) : null}
                <button
                  type="button"
                  className={activeAlias ? 'btn' : 'btn btn-primary'}
                  onClick={() => go(AGENT_CONFIG_PATHS.codexNew)}
                >
                  <Icon name="plus" size={14} /> {activeAlias ? '手动新建目录' : '新建目录'}
                </button>
              </div>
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
                <th>关联上游</th>
                <th>模型</th>
                <th>更新时间</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((profile) => (
                <tr key={profile.id}>
                  <td>
                    <button
                      type="button"
                      className="table-primary-btn"
                      onClick={() => go(AGENT_CONFIG_PATHS.codexProfile(profile.id))}
                    >
                      <span className="table-primary-title" style={{ fontWeight: 'var(--weight-medium)' }}>
                        {profile.name}
                      </span>
                      <span className="mono muted small">{profile.id}</span>
                    </button>
                  </td>
                  <td>
                    {profile.upstreamAlias == null ? (
                      <span className="muted">—</span>
                    ) : (
                      <span className="chip mono">{profile.upstreamAlias}</span>
                    )}
                  </td>
                  <td>{entryCount(profile)}</td>
                  <td className="muted small">
                    {profile.updatedAt && !Number.isNaN(Date.parse(profile.updatedAt))
                      ? new Date(profile.updatedAt).toLocaleString()
                      : '—'}
                  </td>
                  <td className="col-actions">
                    <div className="table-actions">
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => setActivating(profile)}
                      >
                        <Icon name="upload" size={14} /> 应用
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => go(AGENT_CONFIG_PATHS.codexProfile(profile.id))}
                      >
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <ActionButton
                        label="删除"
                        busyLabel="删除中…"
                        icon="trash"
                        tone="danger"
                        title={`删除目录 ${profile.name}`}
                        ariaLabel={`删除目录 ${profile.name}`}
                        busy={deletingId === profile.id}
                        disabled={deletingId !== null}
                        onClick={() => {
                          setDeleteError(null);
                          setConfirmDelete(profile);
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

      {activating !== null ? (
        <ActivateDialog
          profile={activating}
          activeAlias={activeAlias}
          onCancel={() => setActivating(null)}
        />
      ) : null}
      {confirmDelete !== null ? (
        <ConfirmDialog
          title={`删除模型目录「${confirmDelete.name}」？`}
          description="删除后无法恢复；若仍有环境引用此模型目录，需先切换后再删除。"
          tone="danger"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          busy={deletingId === confirmDelete.id}
          error={deleteError}
          onConfirm={() => handleDeleteProfile(confirmDelete)}
          onCancel={() => {
            if (deletingId === null) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
        />
      ) : null}
    </PageShell>
  );
}
