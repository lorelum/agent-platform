import { useEffect, useState } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import { keepPreviousData, useQueries, useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { listResidentAgents, getResidentCandidateOptional } from '@/features/runtime-assets/api';
import { listPublicVersions, publicLabels, type PublicKind, type PublicVersionSummary } from '@/features/resources/public-resources-api';
import { StatusBadge, statusLabel } from '@/components/Badge';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { SearchInput, SegmentedControl } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { listContainers } from '@/api/containers';
import { getSession } from '@/api/auth';
import { createDefaultCodexCatalog, listProfiles } from '@/features/agent-config/codex/api';
import { listOmpConfigs } from '@/features/agent-config/omp/api';
import { providedBindings } from '@/features/agent-config/provided-models';
import { listGitHubConfigs } from '@/features/external-cli/api';
import { GitHubAuthorizationDialog } from '@/features/external-cli/ExternalCLI';
import { wakeContainer } from './api';
import { ConnectionDialog, copyPaseoConnectionUrl } from './ConnectionInfo';
import { OwnerBadge } from './OwnerBadge';

const STATUS_OPTIONS = [
  { value: '', label: '全部状态' },
  ...['creating', 'running', 'released', 'deleting', 'failed'].map((value) => ({
    value,
    label: statusLabel(value),
  })),
];

export default function Containers() {
  const [searchParams, setSearchParams] = useSearchParams();
  const q = searchParams.get('q') ?? '';
  const session = useQuery({ queryKey: queryKeys.session(), queryFn: getSession, staleTime: Infinity });
  const residentAgentsQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.residentAgents(),
    queryFn: listResidentAgents,
    staleTime: Infinity,
  });
  const management = searchParams.get('scope') === 'management';
  const status = searchParams.get('status') ?? '';
  const agent = searchParams.get('agent') ?? '';
  const agentOptions = [
    { value: '', label: '全部 Agent' },
    ...(residentAgentsQuery.data ?? []).map((item) => ({ value: item.id, label: item.displayName })),
  ];
  if (agent && !agentOptions.some((option) => option.value === agent)) {
    agentOptions.push({ value: agent, label: agent });
  }
  const [queryInput, setQueryInput] = useState(q);
  const [pageToken, setPageToken] = useState('');
  const [cursorStack, setCursorStack] = useState<string[]>([]);

  // 返回/前进改变 URL 时同步输入框；输入中的抖动不写回 URL（250ms 后合并一次）。
  useEffect(() => {
    setQueryInput(q);
    setPageToken('');
    setCursorStack([]);
  }, [q, status, agent, management]);
  useEffect(() => {
    if (queryInput === q) return undefined;
    const timer = window.setTimeout(() => {
      setSearchParams(
        (current) => {
          const next = new URLSearchParams(current);
          if (queryInput.trim() === '') next.delete('q');
          else next.set('q', queryInput);
          return next;
        },
        { replace: true },
      );
      setPageToken('');
      setCursorStack([]);
    }, 250);
    return () => window.clearTimeout(timer);
  }, [q, queryInput, setSearchParams]);

  const pageQuery = useQuery({
    queryKey: ['environments', management, q, status, agent, pageToken],
    queryFn: () => withNetworkGuard(() => listContainers({ q, status, agent, pageToken, pageSize: 25 })),
    placeholderData: keepPreviousData,
    retry: false,
    refetchInterval: (query) =>
      query.state.data?.items.some((item) => item.status === 'creating' || item.status === 'deleting') ? 3000 : false,
    refetchIntervalInBackground: false,
  });
  const items = pageQuery.data?.items ?? [];
  const hasFilters = q.trim() !== '' || status !== '' || agent !== '';
  const showLaunchpad =
    pageQuery.isSuccess && items.length === 0 && !management && !hasFilters && cursorStack.length === 0;
  const pageNumber = cursorStack.length + 1;

  function setFilter(key: 'status' | 'agent', value: string) {
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current);
        if (value === '') next.delete(key);
        else next.set(key, value);
        return next;
      },
      { replace: true },
    );
    setPageToken('');
    setCursorStack([]);
  }

  function nextPage() {
    const next = pageQuery.data?.next_page_token;
    if (!next) return;
    setCursorStack((stack) => [...stack, pageToken]);
    setPageToken(next);
  }

  function previousPage() {
    setCursorStack((stack) => {
      if (stack.length === 0) return stack;
      setPageToken(stack[stack.length - 1]);
      return stack.slice(0, -1);
    });
  }

  function clearFilters() {
    setSearchParams(
      (current) => {
        const next = new URLSearchParams(current);
        next.delete('q');
        next.delete('status');
        next.delete('agent');
        return next;
      },
      { replace: true },
    );
    setQueryInput('');
    setPageToken('');
    setCursorStack([]);
  }

  return (
    <PageShell>
      <PageHeader
        title="常驻环境"
        subtitle="云端运行你的专属 AI 编程工作空间，通过 Paseo Desktop 随时连接继续开发。"
        badge={
          session.data?.admin ? (
            <SegmentedControl
              ariaLabel="环境视图"
              value={management ? 'management' : 'personal'}
              onChange={(view) => {
                const next = new URLSearchParams(searchParams);
                next.delete('ownerId');
                if (view === 'management') next.set('scope', view);
                else next.delete('scope');
                setSearchParams(next);
              }}
              options={[
                { value: 'personal', label: '我的环境' },
                { value: 'management', label: '全部环境（管理）' },
              ]}
            />
          ) : null
        }
        actions={
          <>
            <button
              type="button"
              className="btn btn-ghost btn-icon-only btn-refresh"
              aria-label="刷新环境"
              onClick={() => void pageQuery.refetch()}
              disabled={pageQuery.isFetching}
              title="刷新当前页"
            >
              <Icon name="refresh" size={14} className={pageQuery.isFetching ? 'spin' : undefined} />
            </button>
            {!management && !showLaunchpad ? (
              <Link className="btn btn-primary" to="/environments/new">
                <Icon name="plus" size={14} /> 新建环境
              </Link>
            ) : null}
          </>
        }
      />

      {!showLaunchpad && (items.length > 0 || hasFilters || cursorStack.length > 0 || management) ? (
        <div className="page-toolbar" role="search">
          <div className="toolbar-group">
            <SearchInput
              value={queryInput}
              onChange={setQueryInput}
              placeholder="搜索名称或 ID"
              ariaLabel="按名称或 ID 搜索环境"
            />
            <SelectMenu
              ariaLabel="按状态筛选"
              value={status}
              onChange={(value) => setFilter('status', value)}
              options={STATUS_OPTIONS}
            />
            <SelectMenu
              ariaLabel="按实际 Agent 筛选"
              value={agent}
              onChange={(value) => setFilter('agent', value)}
              options={agentOptions}
            />
          </div>
          {hasFilters ? (
            <button type="button" className="btn btn-ghost btn-small" onClick={clearFilters}>
              <Icon name="x" size={14} /> 清空
            </button>
          ) : null}
        </div>
      ) : null}

      <ErrorBanner error={pageQuery.error ?? residentAgentsQuery.error} />

      {pageQuery.isPending ? (
        <Loading label="正在读取环境…" />
      ) : pageQuery.error && !pageQuery.data ? (
        <EmptyState icon="alert">
          <h3>暂时无法读取环境</h3>
          <p>请检查连接，或稍后重试。</p>
          <button type="button" className="btn" onClick={() => void pageQuery.refetch()}>
            重试
          </button>
        </EmptyState>
      ) : items.length === 0 ? (
        !management && !hasFilters && cursorStack.length === 0 ? (
          <EnvironmentLaunchpad isAdmin={session.data?.admin === true} />
        ) : (
          <EmptyState icon={hasFilters ? 'search' : 'server'}>
            <h3>{cursorStack.length ? '本页已没有环境' : hasFilters ? '没有匹配的环境' : '还没有环境'}</h3>
            {cursorStack.length ? (
              <button type="button" className="btn" onClick={previousPage}>
                上一页
              </button>
            ) : hasFilters ? (
              <button type="button" className="btn btn-small" onClick={clearFilters}>
                清空筛选
              </button>
            ) : null}
          </EmptyState>
        )
      ) : (
        <>
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>环境</th>
                  {management ? <th>所有者</th> : null}
                  <th>Agent</th>
                  <th>状态</th>
                  <th>运维连接</th>
                  <th className="col-actions" aria-label="打开" />
                </tr>
              </thead>
              <tbody>
                {items.map((environment) => (
                  <EnvironmentRow
                    key={environment.id}
                    environment={environment}
                    management={management}
                  />
                ))}
              </tbody>
            </table>
          </div>
          {(cursorStack.length > 0 || pageQuery.data?.next_page_token) && (
            <div className="row-between">
              <span className="muted small">
                本页 {items.length} 个环境 · 第 {pageNumber} 页{pageQuery.isFetching ? ' · 更新中…' : ''}
              </span>
              <div className="row">
                <button
                  type="button"
                  className="btn btn-ghost btn-small"
                  onClick={previousPage}
                  disabled={cursorStack.length === 0 || pageQuery.isFetching}
                >
                  <Icon name="arrow-left" size={14} /> 上一页
                </button>
                <button
                  type="button"
                  className="btn btn-ghost btn-small"
                  onClick={nextPage}
                  disabled={!pageQuery.data?.next_page_token || pageQuery.isFetching}
                >
                  下一页 <Icon name="arrow-right" size={14} />
                </button>
              </div>
            </div>
          )}
        </>
      )}
    </PageShell>
  );
}

function EnvironmentRow({
  environment,
  management,
}: {
  environment: Schemas['ContainerSummary'];
  management: boolean;
}) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const toast = useToast();
  const [copying, setCopying] = useState(false);
  const [fallbackConn, setFallbackConn] = useState<{
    connection: Schemas['ContainerConnection'];
    defaultShowManual: boolean;
  } | null>(null);
  const [waking, setWaking] = useState(false);
  const agents = environment.agents ?? [];
  const lifecycleNote = environment.failureReason ? statusLabel(environment.failureReason) : null;
  const mutedRow = environment.status === 'deleting' || environment.status === 'failed';
  const detailPath = `/environments/${encodeURIComponent(environment.id)}${management ? '?scope=management' : ''}`;

  async function copyConnectionUrl() {
    if (copying) return;
    setCopying(true);
    try {
      const result = await copyPaseoConnectionUrl(environment.id);
      if (result.status === 'copied') {
        toast.success(`已复制「${environment.name}」的 Paseo 链接`);
        return;
      }
      if (result.status === 'missing_endpoint') {
        toast.warning('该环境暂未配置外部连接入口');
        setFallbackConn({ connection: result.connection, defaultShowManual: true });
        return;
      }
      toast.warning('自动复制受限，已打开连接参数弹窗供手动复制');
      setFallbackConn({ connection: result.connection, defaultShowManual: false });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '获取 Paseo 链接失败');
    } finally {
      setCopying(false);
    }
  }

  async function onQuickWake() {
    if (waking) return;
    setWaking(true);
    try {
      await withNetworkGuard(() => wakeContainer(environment.id));
      toast.success(`已发起唤醒「${environment.name}」`);
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.all() });
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.injectionTargets() });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '唤醒失败');
    } finally {
      setWaking(false);
    }
  }

  return (
    <tr
      className="env-list-row is-clickable"
      style={mutedRow ? { opacity: 0.72 } : undefined}
      onClick={(event) => {
        if (event.defaultPrevented) return;
        const target = event.target instanceof Element ? event.target : null;
        if (target?.closest('button, a, input, [role="button"]')) return;
        if (window.getSelection()?.toString()) return;
        navigate(detailPath);
      }}
    >
      <td>
        <div className="stack-sm" style={{ gap: 2, minWidth: 180 }}>
          <Link to={detailPath} style={{ fontWeight: 'var(--weight-medium)', overflowWrap: 'anywhere' }}>
            {environment.name}
          </Link>
          <span className="row muted small" style={{ gap: 4, flexWrap: 'nowrap' }}>
            <span className="mono" style={{ overflow: 'hidden', textOverflow: 'ellipsis' }}>
              {environment.id}
            </span>
            <CopyButton value={environment.id} label="复制环境 ID" />
          </span>
        </div>
      </td>
      {management ? (
        <td>
          <OwnerBadge ownerUserId={environment.ownerUserId} username={environment.ownerUsername} />
        </td>
      ) : null}
      <td>
        {agents.length > 0 ? (
          <span className="row" style={{ gap: 6 }}>
            {agents.map((name) => (
              <span key={name} className="chip">
                {name}
              </span>
            ))}
          </span>
        ) : (
          <span className="muted">—</span>
        )}
      </td>
      <td>
        <div className="stack-sm" style={{ gap: 3, alignItems: 'flex-start' }}>
          <StatusBadge value={environment.status} />
          {lifecycleNote ? <span className="muted small">{lifecycleNote}</span> : null}
        </div>
      </td>
      <td>
        {environment.runtime ? <StatusBadge value={environment.runtime.state} /> : <span className="muted">—</span>}
      </td>
      <td className="col-actions">
        <div className="table-actions">
          {environment.status === 'running' ? (
            <button
              type="button"
              className="btn btn-small env-quick-action"
              disabled={copying}
              title="复制 Paseo 连接 URL（tcp://...）"
              onClick={(event) => {
                event.stopPropagation();
                void copyConnectionUrl();
              }}
            >
              <Icon name={copying ? 'spinner' : 'copy'} size={13} className={copying ? 'spin' : undefined} />
              {copying ? '复制中…' : '复制 Paseo 链接'}
            </button>
          ) : environment.status === 'released' ? (
            <button
              type="button"
              className="btn btn-small env-quick-action"
              disabled={waking}
              onClick={(event) => {
                event.stopPropagation();
                void onQuickWake();
              }}
            >
              <Icon name={waking ? 'spinner' : 'power'} size={13} className={waking ? 'spin' : undefined} />
              {waking ? '唤醒中…' : '唤醒'}
            </button>
          ) : null}
        </div>
        {fallbackConn ? (
          <ConnectionDialog
            key={`${environment.id}:fallback`}
            id={environment.id}
            name={environment.name}
            defaultShowManual={fallbackConn.defaultShowManual}
            initialValue={fallbackConn.connection}
            close={() => setFallbackConn(null)}
          />
        ) : null}
      </td>
    </tr>
  );
}

function EnvironmentLaunchpad({ isAdmin }: { isAdmin: boolean }) {
  const queryClient = useQueryClient();
  const toast = useToast();
  const [authorizingGitHub, setAuthorizingGitHub] = useState(false);
  const [creatingCatalog, setCreatingCatalog] = useState(false);

  const candidateQuery = useQuery({
    queryKey: queryKeys.runtimeAssets.resident(),
    queryFn: getResidentCandidateOptional,
    enabled: isAdmin,
    retry: false,
  });
  const githubQuery = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs, retry: false });
  const bindingsQuery = useQuery({
    queryKey: queryKeys.agentConfig.providedBindings('responses'),
    queryFn: () => providedBindings('responses'),
    retry: false,
  });
  const profilesQuery = useQuery({
    queryKey: queryKeys.agentConfig.catalogProfiles('codex'),
    queryFn: async () => (await listProfiles()).items,
    retry: false,
  });
  const ompQuery = useQuery({
    queryKey: queryKeys.agentConfig.ompConfigs(),
    queryFn: async () => (await listOmpConfigs()).items,
    retry: false,
  });
  const sharedKinds: PublicKind[] = ['skill', 'mcp', 'instruction'];
  const sharedQueries = useQueries({
    queries: sharedKinds.map((kind) => ({
      queryKey: ['public-resources', kind] as const,
      queryFn: () => listPublicVersions(kind),
      enabled: !isAdmin,
      retry: false,
    })),
  });
  const sharedHighlights: PublicVersionSummary[] = sharedQueries
    .flatMap((query) => (query.data?.items ?? []).filter((item) => item.current && !item.withdrawn).slice(0, 2))
    .slice(0, 6);

  const githubItems = githubQuery.data?.items ?? [];
  const authorizedGitHub = githubItems.find((item) => item.credentialAvailable);
  const pendingGitHub = githubItems.find((item) => !item.credentialAvailable);
  const activeAlias = bindingsQuery.data?.activeAlias ?? null;
  const matchedCodex = (profilesQuery.data ?? []).find(
    (item) => item.framework === 'codex' && activeAlias && item.upstreamAlias === activeAlias,
  );
  const firstOmp = (ompQuery.data ?? [])[0];
  const step1Done = Boolean(authorizedGitHub);
  const step2Done = Boolean(matchedCodex || firstOmp);
  const completedSteps = (step1Done ? 1 : 0) + (step2Done ? 1 : 0);
  const readyToCreate = step1Done && step2Done;
  const adminMissingCandidate = isAdmin && candidateQuery.isSuccess && candidateQuery.data === null;
  const adminMissingGateway = isAdmin && bindingsQuery.isSuccess && !activeAlias;

  async function onCreateDefaultCatalog() {
    if (!activeAlias || creatingCatalog) return;
    setCreatingCatalog(true);
    try {
      const created = await createDefaultCodexCatalog(activeAlias);
      await queryClient.invalidateQueries({ queryKey: queryKeys.agentConfig.catalogProfiles('codex') });
      toast.success(`已生成默认模型目录「${created.name}」`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '生成配置失败');
    } finally {
      setCreatingCatalog(false);
    }
  }

  return (
    <div className="stack">
      {adminMissingCandidate || adminMissingGateway ? (
        <section className="banner banner-warn launchpad-admin-alert" role="status" aria-label="管理员初始化提醒">
          <Icon name="shield" size={18} />
          <div className="banner-body">
            <strong>平台尚未完成基础初始化</strong>
            <span>
              {adminMissingCandidate && adminMissingGateway
                ? '请先在「运行资产」登记常驻运行组合，并在「模型网关」启用 Responses 上游，团队成员才能顺利创建环境。'
                : adminMissingCandidate
                  ? '尚未登记常驻运行组合，请先前往「运行资产」登记镜像组合。'
                  : '尚未在「模型网关」启用 Responses 上游，请先配置模型供应商。'}
            </span>
          </div>
          <div className="row" style={{ gap: 6, flexShrink: 0 }}>
            {adminMissingCandidate ? (
              <Link className="btn btn-small" to="/runtime-assets">
                前往运行资产
              </Link>
            ) : null}
            {adminMissingGateway ? (
              <Link className="btn btn-small" to="/gateway">
                前往模型网关
              </Link>
            ) : null}
          </div>
        </section>
      ) : null}

      <section className="card launchpad-card stack" aria-label="快速开始">
        <div className="launchpad-hero">
          <div className="launchpad-hero-copy">
            <span className="launchpad-eyebrow">
              <Icon name="server" size={13} />
              快速开始
            </span>
            <h3>3 步启动你的第一个常驻环境</h3>
            <p className="muted small">
              完成 GitHub 授权与模型配置后，即可创建云端工作空间，并用本地 Paseo Desktop 一键连入开发会话。
            </p>
          </div>
          <div className="launchpad-progress" aria-label={`前置准备进度 ${completedSteps}/2`}>
            <div className="launchpad-progress-meta">
              <span className="muted small">前置准备</span>
              <strong className="small">{completedSteps} / 2</strong>
            </div>
            <div className="launchpad-progress-track">
              <span className="launchpad-progress-fill" style={{ width: `${(completedSteps / 2) * 100}%` }} />
            </div>
          </div>
        </div>

        <ol className="launchpad-steps">
          <li className={`launchpad-step${step1Done ? ' is-done' : ' is-active'}`}>
            <div className="launchpad-step-top">
              <span className="launchpad-step-index" aria-hidden="true">
                {step1Done ? <Icon name="check" size={13} /> : '1'}
              </span>
              {step1Done ? (
                <span className="badge badge-ok">已完成</span>
              ) : (
                <span className="badge badge-info">待完成</span>
              )}
            </div>
            <div className="launchpad-step-body">
              <strong>授权 GitHub 账号</strong>
              <p className="muted small">
                {authorizedGitHub ? (
                  <>已连接 <code className="mono">@{authorizedGitHub.login}</code>，容器内可直接操作仓库与 PR。</>
                ) : (
                  '用于云端环境内克隆代码仓库、推送分支与提交 PR，支持网页扫码/验证码一键授权。'
                )}
              </p>
            </div>
            <div className="launchpad-step-foot">
              {step1Done ? (
                <Link className="btn btn-ghost btn-small" to="/external-cli">
                  管理授权
                </Link>
              ) : (
                <button
                  type="button"
                  className="btn btn-primary btn-small"
                  onClick={() => setAuthorizingGitHub(true)}
                >
                  立即授权
                </button>
              )}
            </div>
          </li>

          <li className={`launchpad-step${step2Done ? ' is-done' : step1Done ? ' is-active' : ''}`}>
            <div className="launchpad-step-top">
              <span className="launchpad-step-index" aria-hidden="true">
                {step2Done ? <Icon name="check" size={13} /> : '2'}
              </span>
              {step2Done ? (
                <span className="badge badge-ok">已完成</span>
              ) : !activeAlias && bindingsQuery.isSuccess ? (
                <span className="badge badge-warn">{isAdmin ? '未配置上游' : '待管理员配置'}</span>
              ) : (
                <span className="badge badge-neutral">待准备</span>
              )}
            </div>
            <div className="launchpad-step-body">
              <strong>准备 Agent 模型配置</strong>
              <p className="muted small">
                {matchedCodex ? (
                  <>Codex 目录已就绪：<strong style={{ color: 'var(--ink-primary)' }}>{matchedCodex.name}</strong></>
                ) : firstOmp ? (
                  <>OMP 配置已就绪：<strong style={{ color: 'var(--ink-primary)' }}>{firstOmp.name}</strong></>
                ) : activeAlias ? (
                  <>已检测到网关上游 <code className="mono">{activeAlias}</code>，可直接一键生成默认配置。</>
                ) : isAdmin ? (
                  '尚未在「模型网关」启用 Responses 上游，配置完成后即可一键生成。'
                ) : (
                  '当前尚未配置模型网关，请联系管理员在「模型网关」启用上游；也可先导入本地 OMP 配置。'
                )}
              </p>
            </div>
            <div className="launchpad-step-foot">
              {step2Done ? (
                <Link className="btn btn-ghost btn-small" to={matchedCodex ? '/agent-config/codex' : '/agent-config/omp'}>
                  查看配置
                </Link>
              ) : activeAlias ? (
                <button
                  type="button"
                  className={`btn btn-small${step1Done ? ' btn-primary' : ''}`}
                  disabled={creatingCatalog}
                  onClick={() => void onCreateDefaultCatalog()}
                >
                  {creatingCatalog ? <Icon name="spinner" size={13} className="spin" /> : null}
                  {creatingCatalog ? '生成中…' : '一键生成配置'}
                </button>
              ) : isAdmin ? (
                <Link className="btn btn-primary btn-small" to="/gateway">
                  前往模型网关
                </Link>
              ) : (
                <Link className="btn btn-small" to="/agent-config/omp/new">
                  导入 OMP 配置
                </Link>
              )}
            </div>
          </li>

          <li className={`launchpad-step${readyToCreate ? ' is-active' : ''}`}>
            <div className="launchpad-step-top">
              <span className="launchpad-step-index" aria-hidden="true">3</span>
              {readyToCreate ? (
                <span className="badge badge-ok">已就绪</span>
              ) : (
                <span className="badge badge-neutral">最后一步</span>
              )}
            </div>
            <div className="launchpad-step-body">
              <strong>创建并连接环境</strong>
              <p className="muted small">
                控制台负责创建环境与装配能力；就绪后复制链接，在本地 Paseo Desktop 中连接即可开始写代码与对话。
              </p>
            </div>
            <div className="launchpad-step-foot">
              <Link className={`btn btn-small${readyToCreate ? ' btn-primary' : ''}`} to="/environments/new">
                新建常驻环境
              </Link>
            </div>
          </li>
        </ol>

        {authorizingGitHub ? (
          <GitHubAuthorizationDialog
            target={pendingGitHub ?? 'new'}
            defaultName="默认 GitHub"
            onClose={() => {
              setAuthorizingGitHub(false);
              void queryClient.invalidateQueries({ queryKey: ['github-configs'] });
            }}
          />
        ) : null}
      </section>

      {!isAdmin && sharedHighlights.length > 0 ? (
        <section className="card stack-sm launchpad-shared-section" aria-label="团队共享能力精选">
          <div className="stack-sm" style={{ gap: 2 }}>
            <h3 className="card-title">团队共享精选 · 建好环境就能直接用</h3>
            <p className="muted small" style={{ margin: 0 }}>
              团队已沉淀的 Skill、MCP 工具和用户指令，无需从零配置，可一键保存到你的资源库或安装到环境。
            </p>
          </div>
          <div className="launchpad-shared-grid">
            {sharedHighlights.map((item) => {
              const basePath =
                item.kind === 'skill' ? '/skills' : item.kind === 'mcp' ? '/mcp' : '/instructions';
              const targetPath = `${basePath}?view=shared&highlight=${encodeURIComponent(item.id)}`;
              const iconName = item.kind === 'skill' ? 'skill' : item.kind === 'mcp' ? 'mcp' : 'instructions';
              return (
                <Link key={item.id} to={targetPath} className="launchpad-shared-card">
                  <span className="skill-icon-badge" style={{ width: 32, height: 32 }}>
                    <Icon name={iconName} size={15} />
                  </span>
                  <span className="stack-sm" style={{ gap: 2, minWidth: 0, flex: 1 }}>
                    <span className="row" style={{ gap: 6, flexWrap: 'nowrap' }}>
                      <strong className="truncate">{item.name}</strong>
                      <span className="chip">{publicLabels[item.kind]}</span>
                    </span>
                    <span className="muted small truncate">
                      {item.author} · v{item.version}
                    </span>
                  </span>
                  <Icon name="chevron-right" size={14} className="muted" />
                </Link>
              );
            })}
          </div>
        </section>
      ) : null}
    </div>
  );
}
