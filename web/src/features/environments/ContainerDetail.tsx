import { useEffect, useRef, useState } from 'react';
import { Link, useLocation, useNavigate, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, isRecord, withNetworkGuard } from '../../api/client';
import { getContainer } from '../../api/containers';
import {
  getContainerLogs,
  purgeContainer,
  releaseContainer,
  restartContainer,
  wakeContainer,
} from './api';
import { getCatalogActivationStatus, listProfiles } from '../assembly/catalog/api';
import { providedBindings as gatewayUpstreams } from '../assembly/provided-models';
import {
  ActionButton,
  CopyButton,
  EmptyState,
  ErrorBanner,
  Field,
  Icon,
  InfoBanner,
  Loading,
  PageShell,
  SectionCard,
  SelectMenu,
  StatusBadge,
  statusLabel,
  useToast,
} from '../../shared/ui';
import { OmpApplyPanel } from '../assembly/OmpApplyPanel';
import { ActivateDialog, ActivationEvidence } from '../assembly/CatalogActivateDialog';
import { SkillsPanel } from '../assembly/SkillsPanel';
import { useAssemblyFeedback } from '../assembly/AssemblyFeedback';
import { InstructionsPanel } from '../assembly/InstructionsPanel';
import { getWorkerLark } from '../assembly/lark-api';
import { MCPPanel } from '../assembly/MCPPanel';
import { PluginPanel } from '../assembly/PluginPanel';
import { RuntimeUpdatePanel } from './RuntimeUpdatePanel';
import { ConnectionInfo } from './ConnectionInfo';
import { OwnerBadge, useOwnerNames } from './OwnerBadge';
import { WorkerAgents } from '../custom-agents/Assignments';
import RunHistory from '../custom-agents/RunHistory';

const TABS = ['overview', 'agents', 'resources', 'runs', 'diagnostics'] as const;
type Tab = (typeof TABS)[number];
const TAB_LABELS: Record<Tab, string> = {
  overview: '概览',
  agents: 'Agents',
  resources: '资源',
  runs: '运行',
  diagnostics: '诊断',
};
export default function ContainerDetail({ id }: { id: string }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const toast = useToast();
  const [searchParams, setSearchParams] = useSearchParams();
  const { state } = useLocation();
  const creation =
    isRecord(state) && isRecord(state.creation) && state.creation.containerId === id ? state.creation : null;
  const ownerNames = useOwnerNames(searchParams.get('scope') === 'management');
  const rawTab = searchParams.get('tab');
  const tab: Tab = TABS.includes(rawTab as Tab) ? (rawTab as Tab) : 'overview';
  const [accepted, setAccepted] = useState<{ title: string; note: string } | null>(() =>
    creation ? { title: '创建已受理', note: '' } : null,
  );
  const [busy, setBusy] = useState<'wake' | 'release' | 'restart' | 'purge' | null>(null);
  const busyRef = useRef(false);
  const [error, setError] = useState<unknown>(null);
  const [lifecycleResultUnknown, setLifecycleResultUnknown] = useState(false);

  const detailQuery = useQuery({
    queryKey: ['environment', id],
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
  ) {
    if (busyRef.current) return;
    busyRef.current = true;
    const transition = action === 'wake' || action === 'release';
    setBusy(action);
    setError(null);
    setLifecycleResultUnknown(false);
    setAccepted(null);
    try {
      const result = await withNetworkGuard(request);
      setAccepted({ title, note: note(result) });
      toast.success(toastMessage);
      const status = result.status;
      if (transition && (status === 'creating' || status === 'running' || status === 'released')) {
        queryClient.setQueryData<Schemas['ContainerDetail']>(
          ['environment', id],
          (current) => current && { ...current, status, failureReason: null },
        );
      }
      void queryClient.invalidateQueries({ queryKey: ['environment', id] });
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
    } catch (err) {
      setError(err);
      if (transition && err instanceof ApiError && (err.status === 0 || err.status === 409 || err.status >= 500)) {
        setLifecycleResultUnknown(err.status !== 409);
        void queryClient.invalidateQueries({ queryKey: ['environment', id] });
        void queryClient.invalidateQueries({ queryKey: ['environments'] });
      }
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
    await accept(
      'release',
      () => releaseContainer(id),
      '休眠已受理',
      () => '正在停止实例，数据卷将保留。',
      '已发起休眠，算力释放中（数据卷已保留）',
    );
  }

  async function onRestart() {
    await accept(
      'restart',
      () => restartContainer(id),
      '重启已受理',
      () => '实例正在滚动重建中，请以运行状态与心跳变化确认。',
      '已发起重启，实例正在滚动重建',
    );
  }

  async function onPurge() {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy('purge');
    setError(null);
    try {
      await withNetworkGuard(() => purgeContainer(id));
      toast.success('环境已永久删除');
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
      queryClient.removeQueries({ queryKey: ['environment', id] });
      navigate('/environments', { replace: true });
    } catch (err) {
      setError(err);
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
          to={searchParams.get('scope') === 'management' ? '/environments?scope=management' : '/environments'}
        >
          <Icon name="arrow-left" size={14} /> 环境
        </Link>
      </div>

      {searchParams.get('scope') === 'management' ? (
        <InfoBanner title="管理员维护">
          所有者：{detail ? <OwnerBadge ownerId={detail.ownerUserId} names={ownerNames} /> : '读取中…'}
        </InfoBanner>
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
          {detail ? <ConnectionInfo id={detail.id} /> : null}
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
      {accepted && (accepted.note || !detail || detail.status === 'creating') ? (
        <InfoBanner title={accepted.title}>{accepted.note || '正在准备环境。'}</InfoBanner>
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
              busy={busy}
              onRestart={() => void onRestart()}
              onRelease={() => void onRelease()}
              onPurge={() => void onPurge()}
            />
          ) : null}
          {tab === 'agents' ? <AgentsTab detail={detail} /> : null}
          {tab === 'agents' &&
          searchParams.get('scope') !== 'management' &&
          ownerNames.has(detail.ownerUserId) &&
          (detail.framework === 'omp' || detail.agents?.includes('omp')) ? (
            <WorkerAgents workerId={id} />
          ) : null}
          {tab === 'resources' ? <ResourcesTab detail={detail} /> : null}
          {tab === 'runs' ? <RunHistory key={id} workerId={id} /> : null}
          {tab === 'diagnostics' ? <DiagnosticsTab id={id} detail={detail} /> : null}
        </div>
      )}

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

function Overview({
  detail,
  busy,
  onRestart,
  onRelease,
  onPurge,
}: {
  detail: Schemas['ContainerDetail'];
  busy: 'wake' | 'release' | 'restart' | 'purge' | null;
  onRestart: () => void;
  onRelease: () => void;
  onPurge: () => void;
}) {
  const lark = useQuery({ queryKey: ['worker-lark', detail.id], queryFn: () => getWorkerLark(detail.id), retry: false });
  const canRestart = detail.status === 'running';
  const canRelease = detail.status !== 'creating' && detail.status !== 'released' && detail.status !== 'deleting';
  const canPurge = detail.status === 'released';
  return (
    <div className="stack">
      <div className="env-overview-grid">
        <SectionCard title="外部授权">
          <div className="kv-grid">
            <Field label="GitHub">
              {detail.github ? (
                <div className="stack-sm" style={{ gap: 3 }}>
                  <div className="row" style={{ gap: 6 }}>
                    <strong>{detail.github.name}</strong>
                    <span className={`badge ${detail.github.credentialAvailable ? 'badge-ok' : 'badge-warn'}`}>
                      {detail.github.credentialAvailable ? '凭据已保存' : '待授权'}
                    </span>
                  </div>
                  <span className="muted small">{detail.github.login ? `@${detail.github.login}` : '未绑定账号'}</span>
                </div>
              ) : (
                <span className="muted">未关联</span>
              )}
            </Field>
            <Field label="Lark">
              {lark.isError ? (
                '未确认'
              ) : lark.isPending ? (
                '读取中…'
              ) : lark.data?.supported === false ? (
                '旧交付布局，需显式维护'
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
                        (['missing', 'not_configured'].includes(lark.data.user.status) ? '用户未授权' : '用户未确认')}
                  </span>
                </div>
              ) : (
                <span className="muted">未关联</span>
              )}
            </Field>
          </div>
        </SectionCard>

        <SectionCard title="生命周期">
          <div className="stack">
            <div className="row-between">
              <span className="field-label">运行管理</span>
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
              <span className="field-label">资源清理</span>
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

      <RuntimeUpdatePanel key={detail.id} detail={detail} />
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

function DiagnosticsTab({ id, detail }: { id: string; detail: Schemas['ContainerDetail'] }) {
  const [tailInput, setTailInput] = useState('20');
  const [tail, setTail] = useState<number | null>(null);
  const [auto, setAuto] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const logsQuery = useQuery({
    queryKey: ['environment-logs', id, tail],
    queryFn: () => withNetworkGuard(() => getContainerLogs(id, tail ?? 20)),
    enabled: tail !== null,
    retry: false,
    refetchInterval: auto && tail !== null ? 30000 : false,
    refetchIntervalInBackground: false,
  });

  function loadLogs() {
    const value = Number(tailInput);
    if (!Number.isInteger(value) || value < 1 || value > 10000) {
      setFormError('tail 必须是 1–10000 的整数。');
      return false;
    }
    setFormError(null);
    if (value === tail) void logsQuery.refetch();
    else setTail(value);
    return true;
  }

  return (
    <>
      <SectionCard title="日志">
        <div className="stack">
          <form
            className="row"
            onSubmit={(event) => {
              event.preventDefault();
              loadLogs();
            }}
          >
            <label className="row" style={{ gap: 8 }}>
              <span className="muted small">最近行数</span>
              <input
                type="number"
                className="input"
                style={{ width: 92 }}
                min={1}
                max={10000}
                value={tailInput}
                onChange={(event) => setTailInput(event.target.value)}
                aria-label="日志行数"
              />
            </label>
            <button type="submit" className="btn" disabled={logsQuery.isFetching}>
              <Icon name="refresh" size={14} className={logsQuery.isFetching ? 'spin' : undefined} />
              {logsQuery.isFetching ? '读取中…' : tail === null ? '读取日志' : '刷新日志'}
            </button>
            <SelectMenu
              ariaLabel="日志刷新频率"
              value={auto ? '30' : 'manual'}
              onChange={(value) => {
                if (value === '30' && tail === null && !loadLogs()) return;
                setAuto(value === '30');
              }}
              options={[
                { value: 'manual', label: '手动刷新' },
                { value: '30', label: '每 30 秒刷新' },
              ]}
            />
            {formError !== null ? <span className="form-error">{formError}</span> : null}
          </form>
          <ErrorBanner error={logsQuery.error} />
          {logsQuery.data !== undefined ? (
            <pre className="log-viewer">{logsQuery.data === '' ? '（空日志）' : logsQuery.data}</pre>
          ) : logsQuery.isFetching ? (
            <span className="muted small" role="status">
              正在读取日志…
            </span>
          ) : null}
        </div>
      </SectionCard>

      <SectionCard title="资源事实">
        <ResidentFacts detail={detail} />
      </SectionCard>
    </>
  );
}

function ResidentFacts({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const [open, setOpen] = useState(false);
  const resident = detail.resident;
  if (!resident) return <p className="muted">尚未采集资源事实。</p>;
  return (
    <details
      className="disclosure"
      data-open={open ? 'true' : 'false'}
      onToggle={(event) => setOpen(event.currentTarget.open)}
    >
      <summary className="disclosure-trigger" style={{ listStyle: 'none' }}>
        <span>查看资源引用与原始记录</span>
        <Icon name="chevron-down" size={14} className="disclosure-chevron" />
      </summary>
      <div className="disclosure-content stack">
        <div className="kv-grid">
          <Field label="事实完整">{resident.complete ? '是' : '否'}</Field>
          <Field label="来源">{resident.source ?? '—'}</Field>
          <Field label="Deployment">
            <span className="mono">{resident.deployment ?? '—'}</span>
          </Field>
          <Field label="Service">
            <span className="mono">{resident.service ?? '—'}</span>
          </Field>
          <Field label="ConfigMap">
            <span className="mono">{resident.configMap ?? '—'}</span>
          </Field>
          <Field label="身份 Secret">
            <span className="mono">{resident.identitySecret ?? '—'}</span>
          </Field>
        </div>
        {resident.legacyFacts ? (
          <p className="muted small">
            原镜像：<span className="mono">{resident.legacyFacts.image}</span>；依据：
            {resident.legacyFacts.evidence}
          </p>
        ) : null}
        <pre className="code-block">
          {JSON.stringify(
            {
              volumeClaims: resident.volumeClaims ?? {},
              secretRefs: resident.secretRefs ?? [],
              pvcs: resident.pvcs ?? [],
            },
            null,
            2,
          )}
        </pre>
      </div>
    </details>
  );
}

function CodexApplyPanel({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const [profileId, setProfileId] = useState('');
  const [confirming, setConfirming] = useState(false);
  const [operationId, setOperationId] = useState<string>();
  const feedback = useAssemblyFeedback();
  const tracking = feedback.pending(detail.id, 'catalog');
  const profiles = useQuery({
    queryKey: ['catalog', 'profiles', 'codex'],
    queryFn: async () => (await withNetworkGuard(listProfiles)).items.filter((item) => item.framework === 'codex'),
    retry: false,
  });
  const upstreams = useQuery({
    queryKey: ['provided', 'bindings', 'responses'],
    queryFn: () => withNetworkGuard(gatewayUpstreams),
    retry: false,
  });
  const status = useQuery({
    queryKey: ['catalog-activation', detail.id, operationId ?? 'latest'],
    queryFn: () => withNetworkGuard(() => getCatalogActivationStatus(detail.id, operationId)),
    enabled: !tracking,
    retry: false,
    refetchInterval: (query) => (query.state.data?.status === 'activating' ? 2000 : false),
  });
  const profile = profiles.data?.find((item) => item.id === (profileId || status.data?.profileId));
  return (
    <SectionCard
      title="Codex 模型目录"
      actions={
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={() => void status.refetch()}
          disabled={tracking || status.isFetching}
        >
          <Icon name="refresh" size={14} className={status.isFetching ? 'spin' : undefined} /> 刷新状态
        </button>
      }
    >
      <div className="stack">
        <ErrorBanner error={profiles.error} />
        {tracking ? (
          <p className="muted small">已受理，后台处理中</p>
        ) : (
          <ActivationEvidence status={status.data} loading={status.isPending} error={status.error} />
        )}
        <div className="form-field">
          <div className="form-label-row">
            <span>目标模型目录</span>
          </div>
          <SelectMenu
            ariaLabel="选择 Codex 模型目录"
            value={profile?.id ?? profileId}
            onChange={(value) => {
              setProfileId(value);
              setConfirming(false);
            }}
            placeholder="选择模型目录"
            searchable
            options={(profiles.data ?? []).map((item) => ({ value: item.id, label: item.name, note: item.id }))}
          />
        </div>
        {profile ? (
          confirming ? (
            <ActivateDialog
              key={profile.id}
              profile={profile}
              targetContainer={detail}
              activeAlias={upstreams.data?.activeAlias ?? null}
              onCancel={() => setConfirming(false)}
              onAccepted={(operation) => {
                setOperationId(operation);
                setConfirming(false);
              }}
            />
          ) : (
            <div className="row">
              <button
                type="button"
                className="btn btn-primary"
                onClick={() => setConfirming(true)}
                disabled={tracking || detail.status !== 'running'}
              >
                <Icon name="power" size={14} /> 开始应用模型目录
              </button>
            </div>
          )
        ) : null}
      </div>
    </SectionCard>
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
          <PluginPanel id={detail.id} running={running} agents={agents} />
        </div>
      </section>
    </div>
  );
}
