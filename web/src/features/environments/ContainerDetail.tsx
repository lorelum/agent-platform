import { lazy, Suspense, useEffect, useRef, useState } from 'react';
import { Link, useLocation, useNavigate, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { ApiError, isRecord, withNetworkGuard } from '@/api/client';
import { getSession } from '@/api/auth';
import { getContainer } from '@/api/containers';
import { queryKeys } from '@/api/queryKeys';
import { StatusBadge, statusLabel } from '@/components/Badge';
import { ActionButton, CopyButton } from '@/components/Button';
import { ErrorBanner, InfoBanner, useToast } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Disclosure, EmptyState, Field, Loading, PageShell, SectionCard } from '@/components/Layout';
import { ConfirmDialog } from '@/components/Overlay';
import { OmpApplyPanel } from '@/features/agent-config/omp/OmpApplyPanel';
import { getWorkerLark } from '@/features/external-cli/lark-api';
import { InstructionsPanel } from '@/features/resources/instructions/InstructionsPanel';
import { MCPPanel } from '@/features/resources/mcp/MCPPanel';
import { SkillsPanel } from '@/features/resources/skills/SkillsPanel';
import { purgeContainer, releaseContainer, restartContainer, wakeContainer } from './api';
import { CodexApplyPanel } from './CodexApplyPanel';
import { ConnectionInfo, PaseoQuickConnectCard } from './ConnectionInfo';
import { OwnerBadge } from './OwnerBadge';
import { RuntimeSummaryStrip, RUNTIME_OBSERVATION_REASONS, useRuntimeObservation } from './RuntimeUpdatePanel';

const WorkerAgents = lazy(() =>
  import('@/features/custom-agents/Assignments').then((module) => ({ default: module.WorkerAgents })),
);
const RunHistory = lazy(() => import('@/features/custom-agents/RunHistory'));
const PluginPanel = lazy(() =>
  import('@/features/resources/plugins/PluginPanel').then((module) => ({ default: module.PluginPanel })),
);
const DiagnosticsTab = lazy(() =>
  import('./DiagnosticsTab').then((module) => ({ default: module.DiagnosticsTab })),
);

const TABS = ['overview', 'agents', 'resources', 'runs', 'diagnostics'] as const;
type Tab = (typeof TABS)[number];
const TAB_LABELS: Record<Tab, string> = {
  overview: '概览',
  agents: 'Agent 配置',
  resources: '能力装配',
  runs: '任务记录',
  diagnostics: '运维与诊断',
};

export default function ContainerDetail({ id }: { id: string }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const toast = useToast();
  const session = useQuery({ queryKey: queryKeys.session(), queryFn: getSession, staleTime: Infinity });
  const [searchParams, setSearchParams] = useSearchParams();
  const { state } = useLocation();
  const creation =
    isRecord(state) && isRecord(state.creation) && state.creation.containerId === id ? state.creation : null;
  const management = searchParams.get('scope') === 'management';
  const rawTab = searchParams.get('tab');
  const tab: Tab = TABS.includes(rawTab as Tab) ? (rawTab as Tab) : 'overview';
  const [accepted, setAccepted] = useState<{ title: string; note: string } | null>(() =>
    creation ? { title: '创建已受理', note: '' } : null,
  );
  const [busy, setBusy] = useState<'wake' | 'release' | 'restart' | 'purge' | null>(null);
  const busyRef = useRef(false);
  const [error, setError] = useState<unknown>(null);
  const [lifecycleResultUnknown, setLifecycleResultUnknown] = useState(false);
  const [confirmAction, setConfirmAction] = useState<'restart' | 'release' | 'purge' | null>(null);
  const [confirmError, setConfirmError] = useState<unknown>(null);

  const detailQuery = useQuery({
    queryKey: queryKeys.environments.detail(id),
    queryFn: () => withNetworkGuard(() => getContainer(id)),
    retry: false,
    refetchInterval: (query) =>
      query.state.data?.status === 'creating' || query.state.data?.status === 'deleting' ? 3000 : false,
    refetchIntervalInBackground: false,
  });
  const detail = detailQuery.data;

  function selectTab(next: Tab) {
    const params = new URLSearchParams(searchParams);
    params.set('tab', next);
    params.delete('resource');
    params.delete('runId');
    params.delete('cursor');
    setSearchParams(params, { replace: true });
  }

  async function accept(
    action: Exclude<typeof busy, null>,
    request: () => Promise<{ status: string }>,
    title: string,
    note: (result: { status: string }) => string,
    toastMessage: string,
    reportError: (err: unknown) => void = setError,
  ): Promise<boolean> {
    if (busyRef.current) return false;
    busyRef.current = true;
    const transition = action === 'wake' || action === 'release';
    setBusy(action);
    setError(null);
    setConfirmError(null);
    setLifecycleResultUnknown(false);
    setAccepted(null);
    try {
      const result = await withNetworkGuard(request);
      setAccepted({ title, note: note(result) });
      toast.success(toastMessage);
      const status = result.status;
      if (transition && (status === 'creating' || status === 'running' || status === 'released')) {
        queryClient.setQueryData<Schemas['ContainerDetail']>(
          queryKeys.environments.detail(id),
          (current) => current && { ...current, status, failureReason: null },
        );
      }
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.detail(id) });
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.all() });
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.injectionTargets() });
      return true;
    } catch (err) {
      reportError(err);
      if (transition && err instanceof ApiError && (err.status === 0 || err.status === 409 || err.status >= 500)) {
        if (err.status !== 409) {
          setLifecycleResultUnknown(true);
          toast.warning('操作结果未确认，请核对刷新后的生命周期再决定是否重试');
        }
        void queryClient.invalidateQueries({ queryKey: queryKeys.environments.detail(id) });
        void queryClient.invalidateQueries({ queryKey: queryKeys.environments.all() });
        void queryClient.invalidateQueries({ queryKey: queryKeys.environments.injectionTargets() });
      }
      return false;
    } finally {
      busyRef.current = false;
      setBusy(null);
    }
  }

  async function onWake() {
    await accept(
      'wake',
      () => wakeContainer(id),
      '唤醒已受理',
      (result) => (result.status === 'running' ? '环境已运行。' : `当前状态：${statusLabel(result.status)}`),
      '已发起唤醒，环境正在启动',
    );
  }

  async function onRelease() {
    const ok = await accept(
      'release',
      () => releaseContainer(id),
      '休眠已受理',
      () => '正在停止实例，数据卷将保留。',
      '已发起休眠，算力释放中（数据卷已保留）',
      setConfirmError,
    );
    if (ok) {
      setConfirmAction(null);
      setConfirmError(null);
    }
  }

  async function onRestart() {
    const ok = await accept(
      'restart',
      () => restartContainer(id),
      '重启已受理',
      () => '实例正在滚动重建中，请以运行状态与心跳变化确认。',
      '已发起重启，实例正在滚动重建',
      setConfirmError,
    );
    if (ok) {
      setConfirmAction(null);
      setConfirmError(null);
    }
  }

  async function onPurge() {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy('purge');
    setError(null);
    setConfirmError(null);
    try {
      await withNetworkGuard(() => purgeContainer(id));
      setConfirmAction(null);
      setConfirmError(null);
      toast.success('环境已永久删除');
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.all() });
      void queryClient.invalidateQueries({ queryKey: queryKeys.environments.injectionTargets() });
      queryClient.removeQueries({ queryKey: queryKeys.environments.detail(id) });
      navigate(management ? '/environments?scope=management' : '/environments', { replace: true });
    } catch (err) {
      setConfirmError(err);
    } finally {
      busyRef.current = false;
      setBusy(null);
    }
  }

  const transient = detail?.status === 'creating' || detail?.status === 'deleting';
  const pendingLifecycle =
    busy === 'wake' ? '正在提交唤醒请求…' : busy === 'release' ? '正在提交休眠请求…' : null;
  const initialName = detailQuery.isPending && typeof creation?.name === 'string' ? creation.name : id;
  const status =
    detail?.status ?? (detailQuery.isPending && typeof creation?.status === 'string' ? creation.status : null);

  return (
    <PageShell>
      <div>
        <Link
          className="page-back"
          to={management ? '/environments?scope=management' : '/environments'}
        >
          <Icon name="arrow-left" size={14} /> 环境
        </Link>
      </div>

      {management ? (
        <div className="env-management-bar" role="status">
          <span className="env-management-bar-title">
            <Icon name="shield" size={15} />
            管理员维护
          </span>
          <span className="env-management-bar-sep" aria-hidden="true" />
          <span className="muted">所有者</span>
          {detail ? <OwnerBadge ownerUserId={detail.ownerUserId} username={detail.ownerUsername} /> : <span className="muted">读取中…</span>}
        </div>
      ) : null}
      {detail?.restorePending ? (
        <InfoBanner title="账号禁用恢复待处理">
          此环境保留禁用释放归因。请结合生命周期与失败原因核对；唤醒受理不表示恢复完成。
        </InfoBanner>
      ) : null}

      <header className="env-identity">
        <div className="env-identity-main">
          <div className="env-title-row">
            <h2>{detail?.name ?? initialName}</h2>
            {status ? <StatusBadge value={status} /> : null}
            {transient ? (
              <span className="row muted small" style={{ gap: 5 }}>
                <Icon name="refresh" size={12} className="spin" /> 启动中，自动刷新
              </span>
            ) : null}
          </div>
          <div className="env-identity-meta">
            <span className="row" style={{ gap: 4 }}>
              <span className="mono">{detail?.id ?? id}</span>
              <CopyButton value={detail?.id ?? id} label="复制环境 ID" />
            </span>
            {detail ? <AgentsInline detail={detail} /> : null}
          </div>
        </div>
        <div className="row env-identity-actions">
          {detail ? <ConnectionInfo id={detail.id} name={detail.name} primary={detail.status === 'running'} /> : null}
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void detailQuery.refetch()}
            disabled={detailQuery.isFetching}
            title="刷新详情"
          >
            <Icon name="refresh" size={14} className={detailQuery.isFetching ? 'spin' : undefined} /> 刷新
          </button>
          {detail?.status === 'released' ? (
            <button type="button" className="btn btn-primary" onClick={() => void onWake()} disabled={busy !== null}>
              <Icon name="power" size={14} /> {busy === 'wake' ? '唤醒中…' : '唤醒'}
            </button>
          ) : null}
        </div>
      </header>

      <ErrorBanner error={error ?? detailQuery.error} />
      {lifecycleResultUnknown ? (
        <p className="muted small" role="status">
          操作结果未确认，请核对刷新后的生命周期再决定是否重试。
        </p>
      ) : null}
      {pendingLifecycle ? (
        <p className="row muted small" role="status">
          <Icon name="refresh" size={14} className="spin" /> {pendingLifecycle}
        </p>
      ) : null}
      {status === 'creating' ? (
        <StartingStatusCard
          title={accepted?.title || '环境正在启动'}
          note={accepted?.note || ''}
          detail={detail}
        />
      ) : accepted && accepted.note ? (
        <InfoBanner title={accepted.title}>{accepted.note}</InfoBanner>
      ) : null}
      {detail?.status === 'failed' && detail.failureReason !== null && detail.failureReason !== undefined ? (
        <div className="banner banner-warn" role="alert">
          <Icon name="alert" size={16} />
          <div className="banner-body">
            <strong>{statusLabel(detail.failureReason)}</strong>
            <span>
              {detail.failureReason === 'object_missing'
                ? '保留资源缺失或身份不符；系统不会自动重建。先核对对象、PVC 与备份，再决定恢复或删除。'
                : '生命周期已失败；先查看诊断，修复后再执行唤醒或维护操作。'}
            </span>
          </div>
        </div>
      ) : null}

      <div className="tabs" role="tablist" aria-label="环境详情">
        {TABS.map((value) => (
          <button
            key={value}
            type="button"
            role="tab"
            aria-selected={tab === value}
            className={`tab${tab === value ? ' active' : ''}`}
            onClick={() => selectTab(value)}
          >
            {TAB_LABELS[value]}
          </button>
        ))}
      </div>

      {detailQuery.isPending ? (
        <Loading label="正在读取环境…" />
      ) : detail === undefined ? (
        <EmptyState icon="alert">
          <h3>无法读取环境</h3>
          <p>检查环境 ID 或连接后重试。</p>
          <button type="button" className="btn btn-small" onClick={() => void detailQuery.refetch()}>
            重试
          </button>
        </EmptyState>
      ) : (
        <div className="stack">
          {tab === 'overview' ? (
            <Overview
              detail={detail}
              management={management}
              busy={busy}
              onSelectTab={selectTab}
              onRestart={() => {
                setConfirmError(null);
                setConfirmAction('restart');
              }}
              onRelease={() => {
                setConfirmError(null);
                setConfirmAction('release');
              }}
              onPurge={() => {
                setConfirmError(null);
                setConfirmAction('purge');
              }}
            />
          ) : null}
          {tab === 'agents' ? <AgentsTab detail={detail} /> : null}
          {tab === 'agents' &&
          !management &&
          Boolean(session.data?.id) &&
          session.data?.id === detail.ownerUserId &&
          (detail.framework === 'omp' || detail.agents?.includes('omp')) ? (
            <Suspense fallback={<Loading />}>
              <WorkerAgents workerId={id} />
            </Suspense>
          ) : null}
          {tab === 'resources' ? <ResourcesTab detail={detail} /> : null}
          {tab === 'runs' ? (
            <Suspense fallback={<Loading />}>
              <RunHistory key={id} workerId={id} />
            </Suspense>
          ) : null}
          {tab === 'diagnostics' ? (
            <Suspense fallback={<Loading />}>
              <DiagnosticsTab
                id={id}
                detail={detail}
                showFacts={management || session.data?.admin === true}
              />
            </Suspense>
          ) : null}
        </div>
      )}

      {confirmAction !== null && detail !== undefined ? (
        confirmAction === 'purge' ? (
          <ConfirmDialog
            title={`永久删除「${detail.name}」？`}
            description="将永久删除此环境及里面保存的所有代码、对话记录和数据，操作不可恢复。"
            tone="danger"
            confirmLabel="确认永久删除"
            busyLabel="删除中…"
            busy={busy === 'purge'}
            error={confirmError}
            onConfirm={onPurge}
            onCancel={() => {
              if (busy === null) {
                setConfirmAction(null);
                setConfirmError(null);
              }
            }}
          >
            <Disclosure title="查看将清理的底层资源" variant="inline">
              <p className="muted small" style={{ margin: 0 }}>
                将同步销毁该环境对应的 Deployment、Service、ConfigMap、3 个持久化数据卷（PVC）及全部关联 Secret。
              </p>
            </Disclosure>
          </ConfirmDialog>
        ) : confirmAction === 'release' ? (
          <ConfirmDialog
            title={`休眠「${detail.name}」？`}
            description="休眠会停止进程和终端并释放算力。工作区和持久卷会保留；未写入持久卷的手装软件和个人配置会丢失，唤醒也无法恢复。"
            tone="danger"
            confirmLabel="确认休眠"
            busyLabel="休眠中…"
            busy={busy === 'release'}
            error={confirmError}
            onConfirm={onRelease}
            onCancel={() => {
              if (busy === null) {
                setConfirmAction(null);
                setConfirmError(null);
              }
            }}
          />
        ) : (
          <ConfirmDialog
            title={`重启「${detail.name}」？`}
            description="将滚动重建运行中的实例，当前运行中的进程或未保存会话会中断。"
            tone="primary"
            confirmLabel="确认重启"
            busyLabel="重启中…"
            busy={busy === 'restart'}
            error={confirmError}
            onConfirm={onRestart}
            onCancel={() => {
              if (busy === null) {
                setConfirmAction(null);
                setConfirmError(null);
              }
            }}
          />
        )
      ) : null}
    </PageShell>
  );
}

function AgentsInline({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const agents = detail.agents ?? [];
  if (agents.length === 0) return <span>Agents —</span>;
  return (
    <span className="row" style={{ gap: 6 }} title="保存的 Agent 选集；实际运行结果见运行组合卡片">
      {agents.map((agent) => (
        <span key={agent} className="chip">
          {agent}
        </span>
      ))}
    </span>
  );
}

function StartingStatusCard({
  title,
  note,
  detail,
}: {
  title: string;
  note: string;
  detail?: Schemas['ContainerDetail'];
}) {
  return (
    <section className="card env-creating-card stack-sm" role="status" aria-label="环境启动状态">
      <div className="row-between">
        <div className="row" style={{ gap: 8 }}>
          <Icon name="spinner" size={16} className="spin activity-icon-info" />
          <strong>{title}</strong>
          {detail ? <StartingObservationBadge detail={detail} /> : null}
        </div>
        <span className="muted small">页面会自动刷新</span>
      </div>
      {note ? <p className="small" style={{ margin: 0 }}>{note}</p> : null}
      <p className="muted small" style={{ margin: 0 }}>
        已受理操作，正在等待云端实例与运行通道就绪；实际进度以运行观测状态为准。等待期间可先打开本地 Paseo Desktop，就绪后页面顶部会出现连接入口。
      </p>
    </section>
  );
}

function StartingObservationBadge({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const { actual, observationLabel, stateBadgeTone } = useRuntimeObservation(detail);
  if (!actual || !observationLabel) return null;
  const reasonText =
    actual.reason && RUNTIME_OBSERVATION_REASONS[actual.reason]
      ? `：${RUNTIME_OBSERVATION_REASONS[actual.reason]}`
      : actual.state === 'failed' && actual.reason
        ? `：${actual.reason}`
        : '';
  return (
    <span className={`badge ${stateBadgeTone}`}>
      <span className="badge-dot" aria-hidden="true" />
      {observationLabel}
      {reasonText}
    </span>
  );
}

function Overview({
  detail,
  management,
  busy,
  onSelectTab,
  onRestart,
  onRelease,
  onPurge,
}: {
  detail: Schemas['ContainerDetail'];
  management: boolean;
  busy: 'wake' | 'release' | 'restart' | 'purge' | null;
  onSelectTab: (tab: Tab) => void;
  onRestart: () => void;
  onRelease: () => void;
  onPurge: () => void;
}) {
  const lark = useQuery({ queryKey: ['worker-lark', detail.id], queryFn: () => getWorkerLark(detail.id), retry: false });
  const canRestart = detail.status === 'running';
  const canRelease = detail.status !== 'creating' && detail.status !== 'released' && detail.status !== 'deleting';
  const canPurge = detail.status === 'released';
  const agents = detail.agents ?? [];
  return (
    <div className="stack">
      {!management && detail.status === 'running' ? (
        <PaseoQuickConnectCard id={detail.id} name={detail.name} />
      ) : null}
      <div className="env-overview-grid">
        <SectionCard
          title="环境能力与外部授权"
          actions={
            <div className="row" style={{ gap: 4 }}>
              <button type="button" className="btn btn-ghost btn-small" onClick={() => onSelectTab('agents')}>
                Agent 配置
              </button>
              <button type="button" className="btn btn-ghost btn-small" onClick={() => onSelectTab('resources')}>
                能力装配
              </button>
            </div>
          }
        >
          <div className="kv-grid">
            <Field label="已启用 Agent">
              {agents.length > 0 ? (
                <div className="row" style={{ gap: 6 }}>
                  {agents.map((agent) => (
                    <span key={agent} className="chip">
                      {agent}
                    </span>
                  ))}
                </div>
              ) : (
                <span className="muted">暂未配置</span>
              )}
            </Field>
            <Field label="GitHub 账号">
              {detail.github ? (
                <div className="stack-sm" style={{ gap: 3 }}>
                  <div className="row" style={{ gap: 6 }}>
                    <strong>{detail.github.name}</strong>
                    <span className={`badge ${detail.github.credentialAvailable ? 'badge-ok' : 'badge-warn'}`}>
                      {detail.github.credentialAvailable ? '已授权' : '待授权'}
                    </span>
                  </div>
                  <span className="muted small">{detail.github.login ? `@${detail.github.login}` : '未绑定账号'}</span>
                </div>
              ) : (
                <span className="muted">暂未关联</span>
              )}
            </Field>
            <Field label="飞书 / Lark 应用">
              {lark.isError ? (
                '暂未确认'
              ) : lark.isPending ? (
                '读取中…'
              ) : lark.data?.supported === false ? (
                '当前版本暂不支持，需在「运维与诊断」升级'
              ) : lark.data?.selection ? (
                <div className="stack-sm" style={{ gap: 3 }}>
                  <div className="row" style={{ gap: 6 }}>
                    <strong>{lark.data.selection.name}</strong>
                    <code className="muted small">{lark.data.selection.appId}</code>
                  </div>
                  <span className="muted small">
                    {detail.status !== 'running'
                      ? '环境未运行'
                      : lark.data.user.userName ||
                        lark.data.user.openId ||
                        (['missing', 'not_configured'].includes(lark.data.user.status) ? '用户尚未授权' : '状态待确认')}
                  </span>
                </div>
              ) : (
                <span className="muted">暂未关联（可选）</span>
              )}
            </Field>
          </div>
        </SectionCard>

        <SectionCard title="运行控制">
          <div className="stack">
            <div className="row-between">
              <div className="stack-sm" style={{ gap: 2 }}>
                <span className="field-label">日常操作</span>
                <span className="muted small">休眠会释放算力但保留代码与工作区</span>
              </div>
              <div className="row">
                <ActionButton
                  tone="primary"
                  variant="default"
                  size="default"
                  icon="refresh"
                  label="重启"
                  busyLabel="重启中…"
                  disabled={!canRestart || busy !== null}
                  busy={busy === 'restart'}
                  onClick={onRestart}
                />
                <ActionButton
                  tone="danger"
                  variant="default"
                  size="default"
                  icon="pause"
                  label="休眠"
                  busyLabel="休眠中…"
                  disabled={!canRelease || busy !== null}
                  busy={busy === 'release'}
                  onClick={onRelease}
                />
              </div>
            </div>

            <div className="section-divider" style={{ margin: 0 }} />

            <div className="row-between">
              <div className="stack-sm" style={{ gap: 2 }}>
                <span className="field-label">危险操作</span>
                <span className="muted small">
                  {canPurge ? '永久删除环境及全部工作区数据' : '需先休眠环境后才能永久删除'}
                </span>
              </div>
              <div className="row">
                <ActionButton
                  variant="danger"
                  size="default"
                  icon="trash"
                  label="永久删除"
                  busyLabel="删除中…"
                  disabled={!canPurge || busy !== null}
                  busy={busy === 'purge'}
                  onClick={onPurge}
                />
              </div>
            </div>
          </div>
        </SectionCard>
      </div>

      <RuntimeSummaryStrip key={detail.id} detail={detail} onOpenDiagnostics={() => onSelectTab('diagnostics')} />
    </div>
  );
}

function AgentsTab({ detail }: { detail: Schemas['ContainerDetail'] }) {
  return (
    <>
      {detail.agents?.includes('codex') ? <CodexApplyPanel key={detail.id} detail={detail} /> : null}
      {detail.agents?.includes('omp') || detail.omp ? <OmpApplyPanel detail={detail} /> : null}
    </>
  );
}

function ResourcesTab({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const [params] = useSearchParams();
  const resource = params.get('resource');
  useEffect(() => {
    if (resource === 'skill' || resource === 'instruction' || resource === 'mcp' || resource === 'plugin') {
      document.getElementById(`env-resource-${resource}`)?.scrollIntoView({ block: 'nearest' });
    }
  }, [resource]);

  const running = detail.status === 'running';
  const agents = detail.agents ?? [];
  return (
    <div className="env-resources-grid">
      <section id="env-resource-left" className="stack" aria-label="Skill 和用户指令">
        <div id="env-resource-skill">
          <SkillsPanel id={detail.id} workerName={detail.name} running={running} />
        </div>
        <div id="env-resource-instruction">
          <InstructionsPanel id={detail.id} workerName={detail.name} running={running} agents={agents} />
        </div>
      </section>
      <section id="env-resource-right" className="stack" aria-label="MCP、Plugin 和 Hook">
        <div id="env-resource-mcp">
          <MCPPanel id={detail.id} workerName={detail.name} running={running} agents={agents} />
        </div>
        <div id="env-resource-plugin">
          <Suspense fallback={<Loading />}>
            <PluginPanel id={detail.id} workerName={detail.name} running={running} agents={agents} />
          </Suspense>
        </div>
      </section>
    </div>
  );
}
