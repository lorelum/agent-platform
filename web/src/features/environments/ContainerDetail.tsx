import { useEffect, useRef, useState } from 'react';
import { Link, useLocation, useNavigate, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ArrowClockwise, Pause, Power } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { ApiError, isRecord, withNetworkGuard } from '../../api/client';
import { getContainer } from '../../api/containers';
import { getContainerConfig, getContainerLogs, purgeContainer, releaseContainer, restartContainer, updateContainerConfig, wakeContainer } from './api';
import { listProfiles, getCatalogActivationStatus } from '../assembly/catalog/api';
import { providedBindings as gatewayUpstreams } from '../assembly/provided-models';
import {
  CopyButton,
  Dialog,
  EmptyState,
  ErrorBanner,
  Field,
  Icon,
  InfoBanner,
  Loading,
  SelectMenu,
  StatusBadge,
  YamlEditor,
  statusLabel,
  useUnsavedChanges,
} from '../../shared/ui';
import { OmpApplyPanel } from '../assembly/OmpApplyPanel';
import { ActivateDialog, ActivationEvidence } from '../assembly/CatalogActivateDialog';
import { parseYaml } from '../../shared/yaml';
import '../../shared/apply-panels.css';
import './environments.css';
import { SkillsPanel } from '../assembly/SkillsPanel';
import { useAssemblyFeedback } from '../assembly/AssemblyFeedback';
import { InstructionsPanel } from '../assembly/InstructionsPanel';
import { getWorkerLark } from '../assembly/lark-api';
import { MCPPanel } from '../assembly/MCPPanel';
import { PluginPanel } from '../assembly/PluginPanel';
import { RuntimeUpdatePanel } from './RuntimeUpdatePanel';
import { ConnectionInfo } from './ConnectionInfo';
import { OwnerBadge, useOwnerNames } from './OwnerBadge';
import { formatNativeLogin } from './native-login';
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
type ConfirmAction = 'restart' | 'release' | 'purge';

export default function ContainerDetail({ id }: { id: string }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const { state } = useLocation();
  const creation = isRecord(state) && isRecord(state.creation) && state.creation.containerId === id
    ? state.creation
    : null;
  const ownerNames = useOwnerNames(searchParams.get('scope') === 'management');
  const rawTab = searchParams.get('tab');
  const tab: Tab = TABS.includes(rawTab as Tab) ? (rawTab as Tab) : 'overview';
  const [accepted, setAccepted] = useState<{ title: string; note: string } | null>(() => creation
    ? { title: '创建已受理', note: '' }
    : null);
  const [busy, setBusy] = useState<'wake' | 'release' | 'restart' | 'purge' | null>(null);
  const busyRef = useRef(false);
  const [confirm, setConfirm] = useState<ConfirmAction | null>(null);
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
  ) {
    if (busyRef.current) return;
    busyRef.current = true;
    const transition = action === 'wake' || action === 'release';
    setBusy(action);
    setError(null);
    setLifecycleResultUnknown(false);
    setAccepted(null);
    if (action === 'release') setConfirm(null);
    try {
      const result = await withNetworkGuard(request);
      setAccepted({ title, note: note(result) });
      setConfirm(null);
      const status = result.status;
      if (transition && (status === 'creating' || status === 'running' || status === 'released')) {
        queryClient.setQueryData<Schemas['ContainerDetail']>(['environment', id], (current) =>
          current && { ...current, status, failureReason: null },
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
      (result) =>
        result.status === 'running'
          ? '环境已运行。'
          : `当前状态：${statusLabel(result.status)}`,
    );
  }

  async function onRelease() {
    await accept(
      'release',
      () => releaseContainer(id),
      '释放已受理',
      () => '正在停止副本，保留数据卷。',
    );
  }

  async function onRestart() {
    await accept(
      'restart',
      () => restartContainer(id),
      '重启已受理',
      () => 'Pod 滚动重建中。running 不表示重建完成，请以运行实例与心跳变化确认。',
    );
  }

  async function onPurge() {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy('purge');
    setError(null);
    try {
      await withNetworkGuard(() => purgeContainer(id));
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
  const pendingLifecycle = busy === 'wake' ? '正在提交唤醒请求…' : busy === 'release' ? '正在提交释放请求…' : null;
  const initialName = detailQuery.isPending && typeof creation?.name === 'string' ? creation.name : id;
  const status = detail?.status ?? (detailQuery.isPending && typeof creation?.status === 'string' ? creation.status : null);

  return (
    <div className={tab === 'resources' ? 'page env-detail env-detail-resources' : 'page env-detail'}>
      <div>
        <Link className="back-link" to={searchParams.get('scope') === 'management' ? '/environments?scope=management' : '/environments'}>
          <Icon name="arrow-left" size={14} /> 环境
        </Link>
      </div>

      {searchParams.get('scope') === 'management' ? <InfoBanner title="管理员维护">所有者：{detail ? <OwnerBadge ownerId={detail.ownerUserId} names={ownerNames} /> : '读取中…'}</InfoBanner> : null}
      {detail?.restorePending ? <InfoBanner title="账号禁用恢复待处理">此环境保留禁用释放归因。请结合生命周期与失败原因核对；唤醒受理不表示恢复完成。</InfoBanner> : null}
      <div className="env-identity">
        <div className="env-identity-main">
          <div className="env-title-row">
            <h2>{detail?.name ?? initialName}</h2>
            {status ? <StatusBadge value={status} /> : null}
            {transient ? (
              <span className="env-inline-note">
                <Icon name="refresh" size={12} className="spin" /> 准备中，自动刷新
              </span>
            ) : null}
          </div>
          <div className="env-identity-meta">
            <span className="env-id">
              <span className="mono">{detail?.id ?? id}</span>
              <CopyButton value={detail?.id ?? id} label="复制环境 ID" />
            </span>
            {detail ? <AgentsInline detail={detail} /> : null}
          </div>
        </div>
        <div className="env-identity-actions">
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
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void onWake()}
              disabled={busy !== null}
            >
              <Icon name="power" size={14} /> {busy === 'wake' ? '唤醒中…' : '唤醒'}
            </button>
          ) : null}
        </div>
      </div>

      <ErrorBanner error={confirm === null ? error ?? detailQuery.error : detailQuery.error} />
      {lifecycleResultUnknown ? <p className="env-inline-note" role="status">操作结果未确认，请核对刷新后的生命周期再决定是否重试。</p> : null}
      {pendingLifecycle ? (
        <p className="env-inline-note" role="status"><Icon name="refresh" size={14} className="spin" /> {pendingLifecycle}</p>
      ) : null}
      {accepted && (accepted.note || !detail || detail.status === 'creating') ? (
        <InfoBanner title={accepted.title}>{accepted.note || '正在准备环境。'}</InfoBanner>
      ) : null}
      {detail?.status === 'failed' && detail.failureReason !== null && detail.failureReason !== undefined ? (
        <div className="banner banner-warn" role="alert">
          <div className="banner-title">{statusLabel(detail.failureReason)}</div>
          <div>
            {detail.failureReason === 'object_missing'
              ? '保留资源缺失或身份不符；系统不会自动重建。先核对对象、PVC 与备份，再决定恢复或删除。'
              : '生命周期已失败；先查看诊断，修复后再执行唤醒或维护操作。'}
          </div>
        </div>
      ) : null}

      <div className="env-tabs" role="tablist" aria-label="环境详情">
        {TABS.map((value) => (
          <button
            key={value}
            type="button"
            role="tab"
            aria-selected={tab === value}
            className="env-tab"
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
          <strong>无法读取环境</strong>
          <span>检查环境 ID 或连接后重试。</span>
          <button type="button" className="btn btn-small" onClick={() => void detailQuery.refetch()}>
            重试
          </button>
        </EmptyState>
      ) : (
        <div className="env-panel">
          {tab === 'overview' ? (
            <>
              <Overview detail={detail} busy={busy} onAsk={(action) => { setError(null); setConfirm(action); }} onWake={() => void onWake()} />
              <ExpectedConfigDisclosure key={id} id={id} />
            </>
          ) : null}
          {tab === 'agents' ? <AgentsTab detail={detail} /> : null}
          {tab === 'agents' && searchParams.get('scope') !== 'management' && ownerNames.has(detail.ownerUserId)
            && (detail.framework === 'omp' || detail.agents?.includes('omp')) ? <WorkerAgents workerId={id} /> : null}
          {tab === 'resources' ? <ResourcesTab detail={detail} /> : null}
          {tab === 'runs' && <RunHistory key={id} workerId={id} />}
          {tab === 'diagnostics' ? <DiagnosticsTab id={id} detail={detail} /> : null}
        </div>
      )}

      {confirm !== null && detail !== undefined ? (
        <ConfirmDialog
          action={confirm}
          detail={detail}
          busy={busy !== null}
          error={error}
          onCancel={() => setConfirm(null)}
          onConfirm={() => {
            if (confirm === 'restart') void onRestart();
            else if (confirm === 'release') void onRelease();
            else void onPurge();
          }}
        />
      ) : null}
    </div>
  );
}

function AgentsInline({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const agents = detail.agents ?? [];
  if (agents.length === 0) return <span>Agents —</span>;
  return (
    <span className="env-agent-list" title="保存的 Agent 选集；实际运行结果见运行组合卡片">
      {agents.map((agent) => (
        <span key={agent} className="env-agent">
          {agent}
        </span>
      ))}
    </span>
  );
}

function Overview({
  detail,
  busy,
  onAsk,
  onWake,
}: {
  detail: Schemas['ContainerDetail'];
  busy: string | null;
  onAsk: (action: ConfirmAction) => void;
  onWake: () => void;
}) {
  const lark = useQuery({ queryKey: ['worker-lark', detail.id], queryFn: () => getWorkerLark(detail.id), retry: false });
  const canWake = detail.status === 'released';
  const canRestart = detail.status === 'running';
  const canRelease =
    detail.status !== 'creating' && detail.status !== 'released' && detail.status !== 'deleting';
  const canPurge = detail.status === 'released';
  const login = formatNativeLogin(detail.paseoUrl);
  return (
    <>
      <section className="card">
        <div className="section-head">
          <h3>连接与授权</h3>
        </div>
        <div className="env-facts">
          <Field label="原生入口">
            {login ? (
              <div>
                <span className="env-native-address">
                  <span className="mono">{login.authority}</span>
                  <CopyButton value={login.authority} label="复制原生连接地址" />
                </span>
                <div><small className="muted">Paseo Desktop：{login.ssl ? '开启 SSL' : '关闭 SSL'}</small></div>
              </div>
            ) : <span className="muted">未配置入口</span>}
          </Field>
          <Field label="GitHub">
            {detail.github ? (
              <div className="row">
                <strong>{detail.github.name}</strong><span>{detail.github.login || '未绑定账号'}</span>
                <span className="badge">{detail.github.credentialAvailable ? '凭据已保存' : '待授权'}</span>
              </div>
            ) : '未关联'}
          </Field>
          <Field label="Lark">{lark.isError ? '未确认' : lark.isPending ? '读取中…' : lark.data?.supported === false ? '旧交付布局，需显式维护' : lark.data?.selection ? <div className="stack">
            <div className="row"><strong>{lark.data.selection.name}</strong><code className="muted">{lark.data.selection.appId}</code></div>
            <span>{detail.status !== 'running' ? '环境未运行' : lark.data.user.userName || lark.data.user.openId || (['missing', 'not_configured'].includes(lark.data.user.status) ? '用户未授权' : '用户未确认')}</span>
          </div> : '未关联'}</Field>
        </div>
      </section>

      <section className="card stack">
        <div className="section-head">
          <h3>生命周期</h3>
        </div>
        <div className="env-lifecycle-group">
          <span className="resource-meta">运行管理</span>
          <div className="env-actions">
            <button type="button" className="btn" onClick={onWake} disabled={!canWake || busy !== null}>
              <Power size={14} weight="regular" className="icon" aria-hidden="true" /> {busy === 'wake' ? '唤醒中…' : '唤醒'}
            </button>
            <button
              type="button"
              className="btn"
              onClick={() => onAsk('restart')}
              disabled={!canRestart || busy !== null}
            >
              <ArrowClockwise size={14} weight="regular" className="icon" aria-hidden="true" /> 重启
            </button>
            <button
              type="button"
              className="btn"
              onClick={() => onAsk('release')}
              disabled={!canRelease || busy !== null}
            >
              <Pause size={14} weight="regular" className="icon" aria-hidden="true" /> {busy === 'release' ? '释放中…' : '释放'}
            </button>
          </div>
        </div>
        <RuntimeUpdatePanel key={detail.id} detail={detail} />
        <div className="env-lifecycle-group">
          <span className="resource-meta">资源清理</span>
          <div className="env-actions">
            <button
              type="button"
              className="btn btn-danger"
              onClick={() => onAsk('purge')}
              disabled={!canPurge || busy !== null}
            >
              <Icon name="trash" size={14} /> 永久删除
            </button>
          </div>
        </div>
      </section>
    </>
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
      <section className="card">
        <div className="section-head">
          <h3>日志</h3>
        </div>
        <form
          className="env-log-toolbar"
          onSubmit={(event) => {
            event.preventDefault();
            loadLogs();
          }}
        >
          <label className="env-log-count">
            <span>最近行数</span>
            <input type="number" min={1} max={10000} value={tailInput}
              onChange={(event) => setTailInput(event.target.value)} aria-label="日志行数" />
          </label>
          <button type="submit" className="btn btn-small" disabled={logsQuery.isFetching}>
            <Icon name="refresh" size={14} className={logsQuery.isFetching ? 'spin' : undefined} />
            {logsQuery.isFetching ? '读取中…' : tail === null ? '读取日志' : '刷新日志'}
          </button>
          <div className="env-log-refresh">
            <SelectMenu ariaLabel="日志刷新频率" value={auto ? '30' : 'manual'}
              onChange={(value) => {
                if (value === '30' && tail === null && !loadLogs()) return;
                setAuto(value === '30');
              }}
              options={[{ value: 'manual', label: '手动刷新' }, { value: '30', label: '每 30 秒刷新' }]} />
          </div>
          {formError !== null ? <span className="env-form-error">{formError}</span> : null}
        </form>
        <ErrorBanner error={logsQuery.error} />
        {logsQuery.data !== undefined ? (
          <pre className="env-log">{logsQuery.data === '' ? '（空日志）' : logsQuery.data}</pre>
        ) : logsQuery.isFetching ? <span className="resource-meta" role="status">正在读取日志…</span> : null}
      </section>

      <section className="card">
        <div className="section-head">
          <h3>资源事实</h3>
        </div>
        <ResidentFacts detail={detail} />
      </section>
    </>
  );
}

function ResidentFacts({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const resident = detail.resident;
  if (!resident) return <p className="muted">尚未采集资源事实。</p>;
  return (
    <details className="env-disclosure">
      <summary>查看资源引用与原始记录</summary>
      <div className="env-disclosure-body">
        <div className="env-facts">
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
          <p className="muted">
            原镜像：<span className="mono">{resident.legacyFacts.image}</span>；依据：
            {resident.legacyFacts.evidence}
          </p>
        ) : null}
        <pre className="env-code-block">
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
  const upstreams = useQuery({ queryKey: ['provided', 'bindings', 'responses'], queryFn: () => withNetworkGuard(gatewayUpstreams), retry: false });
  const status = useQuery({
    queryKey: ['catalog-activation', detail.id, operationId ?? 'latest'],
    queryFn: () => withNetworkGuard(() => getCatalogActivationStatus(detail.id, operationId)),
    enabled: !tracking,
    retry: false,
    refetchInterval: (query) => query.state.data?.status === 'activating' ? 2000 : false,
  });
  const profile = profiles.data?.find((item) => item.id === (profileId || status.data?.profileId));
  return (
    <section className="card env-apply">
      <div className="section-head">
        <h3>Codex 模型目录</h3>
        <button type="button" className="btn btn-ghost btn-small" onClick={() => void status.refetch()} disabled={tracking || status.isFetching}>
          <Icon name="refresh" size={14} className={status.isFetching ? 'spin' : undefined} /> 刷新状态
        </button>
      </div>
      <ErrorBanner error={profiles.error} />
      {tracking ? <p className="muted">已受理，后台处理中</p> : <ActivationEvidence status={status.data} loading={status.isPending} error={status.error} />}
      <div className="form-field">
        <span>目标模型目录</span>
        <SelectMenu ariaLabel="选择 Codex 模型目录" value={profile?.id ?? profileId} onChange={(value) => { setProfileId(value); setConfirming(false); }}
          placeholder="选择模型目录" searchable
          options={(profiles.data ?? []).map((item) => ({ value: item.id, label: item.name, note: item.id }))} />
      </div>
      {profile ? confirming ? (
        <ActivateDialog key={profile.id} profile={profile} targetContainer={detail}
          activeAlias={upstreams.data?.activeAlias ?? null} onCancel={() => setConfirming(false)}
          onAccepted={(operation) => { setOperationId(operation); setConfirming(false); }} />
      ) : <button type="button" className="btn" onClick={() => setConfirming(true)} disabled={tracking || detail.status !== 'running'}>开始应用模型目录</button> : null}
    </section>
  );
}

function ExpectedConfigDisclosure({ id }: { id: string }) {
  const [open, setOpen] = useState(false);
  return (
    <details className="env-advanced-config" onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary><Icon name="code" /> 高级：附加配置</summary>
      <ExpectedConfigCard id={id} open={open} />
    </details>
  );
}

function ExpectedConfigCard({ id, open }: { id: string; open: boolean }) {
  const queryClient = useQueryClient();
  const [draft, setDraft] = useState<{ text: string; version: number } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const configQuery = useQuery({
    queryKey: ['environment-config', id],
    queryFn: () => withNetworkGuard(() => getContainerConfig(id)),
    enabled: open,
    retry: false,
  });
  const current = configQuery.data;
  const text = draft?.text ?? (current?.config == null ? '' : JSON.stringify(current.config, null, 2));
  const unsavedChanges = useUnsavedChanges(draft !== null);

  async function save() {
    if (draft === null || busy) return;
    setFormError(null);
    setNotice(null);
    setError(null);
    let parsed: unknown = {};
    if (text.trim() !== '') {
      const result = parseYaml(text);
      if (result.error !== null) {
        setFormError(`config：${result.error}`);
        return;
      }
      parsed = result.doc.toJS();
    }
    if (!isRecord(parsed)) {
      setFormError('config 顶层必须是对象。');
      return;
    }
    setBusy(true);
    try {
      const result = await withNetworkGuard(() =>
        updateContainerConfig(id, {
          version: draft.version,
          config: parsed,
        }),
      );
      setNotice(`已保存附加配置（v${result.version}）；未修改 Agent 原生配置。`);
      await queryClient.invalidateQueries({ queryKey: ['environment-config', id] });
      setDraft(null);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function discardAndReload() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      await configQuery.refetch({ throwOnError: true });
      setDraft(null);
      setFormError(null);
      setNotice(null);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      {unsavedChanges}
      <div className="section-head">
        <div>
          <h3>附加配置</h3>
          <span className="muted">平台附加 JSON，不修改 Agent 原生配置。</span>
        </div>
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={() => void configQuery.refetch()}
          disabled={busy || configQuery.isFetching}
        >
          <Icon name="refresh" size={14} className={configQuery.isFetching ? 'spin' : undefined} /> 刷新
        </button>
      </div>
      <ErrorBanner error={error ?? configQuery.error} />
      {configQuery.isPending ? <Loading label="读取附加配置…" /> : null}
      {current ? (
        <div className="stack">
          <YamlEditor
            value={text}
            onChange={(value) => {
              setDraft({ text: value, version: draft?.version ?? current.version });
              setFormError(null);
            }}
            readOnly={busy}
            ariaLabel="附加配置 YAML"
            compact
          />
          {formError !== null ? (
            <div className="env-form-error" role="alert">
              {formError}
            </div>
          ) : null}
          {notice !== null ? <InfoBanner title="已保存">{notice}</InfoBanner> : null}
          <div className="row">
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void save()}
              disabled={busy || draft === null}
            >
              <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} />
              {busy ? '处理中…' : '保存附加配置'}
            </button>
            {draft !== null ? (
              <button type="button" className="btn btn-ghost" onClick={() => void discardAndReload()} disabled={busy || configQuery.isFetching}>
                放弃草稿并加载最新配置
              </button>
            ) : null}
          </div>
        </div>
      ) : null}
    </section>
  );
}

function ConfirmDialog({
  action,
  detail,
  busy,
  error,
  onCancel,
  onConfirm,
}: {
  action: ConfirmAction;
  detail: Schemas['ContainerDetail'];
  busy: boolean;
  error: unknown;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const title = `${action === 'restart' ? '重启' : action === 'release' ? '释放' : '永久删除'}「${detail.name}」？`;
  const body =
    action === 'restart'
      ? '滚动重建 Pod，会中断在途会话；非 PVC 临时文件可能丢失。'
      : action === 'release'
        ? '副本缩到 0，停止算力并中断在途会话；对象与 PVC 保留。'
        : `删除「${detail.name}」的 Deployment、PVC、ConfigMap 与 Secret，不可恢复。`;
  return (
    <Dialog title={title} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <p>{body}</p>
        {action === 'purge' ? <p className="muted">只在已释放状态下可用；审计记录保留。</p> : null}
        <ErrorBanner error={error} />
        <div className="row">
          <button
            type="button"
            className={action === 'purge' ? 'btn btn-danger' : 'btn btn-primary'}
            onClick={onConfirm}
            disabled={busy}
          >
            <Icon
              name={busy ? 'refresh' : action === 'purge' ? 'trash' : 'power'}
              size={14}
              className={busy ? 'spin' : undefined}
            />
            {busy
              ? '执行中…'
              : action === 'restart'
                ? '确认重启'
                : action === 'release'
                  ? '确认释放'
                  : '确认永久删除'}
          </button>
          <button type="button" className="btn btn-ghost" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}

function ResourcesTab({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const [params] = useSearchParams();
  const resource = params.get('resource');
  const [fold, setFold] = useState<{ side: 'left' | 'right'; collapsed: boolean } | null>(null);
  const collapsed = fold?.collapsed ? fold.side : null;
  const [nearDivider, setNearDivider] = useState(false);
  const dividerRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (resource === 'skill' || resource === 'instruction' || resource === 'mcp' || resource === 'plugin') {
      document.getElementById(`env-resource-${resource}`)?.scrollIntoView({ block: 'nearest' });
    }
  }, [resource]);

  const running = detail.status === 'running';
  const agents = detail.agents ?? [];
  return <div className="env-resource-grid" data-fold-side={fold?.side} data-collapsed={collapsed ?? undefined} data-near-divider={nearDivider || undefined}
    onPointerMove={(event) => {
      const divider = dividerRef.current;
      if (!divider || event.pointerType === 'touch' || !(event.target instanceof Node) || !event.currentTarget.contains(event.target)) return;
      const bounds = divider.getBoundingClientRect();
      setNearDivider(bounds.width > 0
        && Math.abs(event.clientX - (bounds.left + bounds.width / 2)) <= 200
        && Math.abs(event.clientY - (bounds.top + bounds.height / 2)) <= 200);
    }}
    onPointerLeave={() => setNearDivider(false)}>
    <section id="env-resource-left" className="env-resource-column" aria-label="Skill 和用户指令" tabIndex={0}>
      <div id="env-resource-skill"><SkillsPanel id={detail.id} workerName={detail.name} running={running} /></div>
      <div id="env-resource-instruction"><InstructionsPanel id={detail.id} running={running} agents={agents} /></div>
    </section>
    <div className="env-resource-divider" ref={dividerRef}>
      {(['left', 'right'] as const).map((side) => {
        if (collapsed && collapsed !== side) return null;
        const label = `${collapsed === side ? '展开' : '收起'}${side === 'left' ? '左' : '右'}列`;
        return <button key={side} type="button" className="env-resource-fold" data-side={side} aria-label={label} title={label}
          aria-controls={`env-resource-${side}`} aria-expanded={collapsed !== side}
          onClick={() => setFold({ side, collapsed: collapsed !== side })} />;
      })}
    </div>
    <section id="env-resource-right" className="env-resource-column" aria-label="MCP、Plugin 和 Hook" tabIndex={0}>
      <div id="env-resource-mcp"><MCPPanel id={detail.id} running={running} agents={agents} /></div>
      <div id="env-resource-plugin" className="env-resource-extensions"><PluginPanel id={detail.id} running={running} agents={agents} /></div>
    </section>
  </div>;
}
