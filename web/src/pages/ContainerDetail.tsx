import { useRef, useState } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { ApiError, isRecord, withNetworkGuard } from '../api/client';
import {
  collectResidentFacts,
  getContainer,
  getContainerConfig,
  getContainerLogs,
  purgeContainer,
  releaseContainer,
  restartContainer,
  updateContainerConfig,
  updateResidentCombination,
  wakeContainer,
  listOmpConfigs,
  type OmpConfigProfile,
} from '../api/endpoints';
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
} from '../ui';
import { OmpApplyPanel } from './OmpApplyPanel';
import { parseYaml } from '../yaml';
import './environments.css';

const TABS = ['overview', 'agents', 'runtime', 'diagnostics', 'maintenance'] as const;
type Tab = (typeof TABS)[number];
const TAB_LABELS: Record<Tab, string> = {
  overview: '概览',
  agents: 'Agents',
  runtime: '运行通道',
  diagnostics: '诊断',
  maintenance: '维护',
};
type ConfirmAction = 'restart' | 'release' | 'purge';

export default function ContainerDetail({ id }: { id: string }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const rawTab = searchParams.get('tab');
  const tab: Tab = TABS.includes(rawTab as Tab) ? (rawTab as Tab) : 'overview';
  const [accepted, setAccepted] = useState<{ title: string; note: string } | null>(null);
  const [busy, setBusy] = useState<'wake' | 'release' | 'restart' | 'purge' | null>(null);
  const [confirm, setConfirm] = useState<ConfirmAction | null>(null);
  const [error, setError] = useState<unknown>(null);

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
    setSearchParams(params, { replace: true });
  }

  async function accept(
    action: Exclude<typeof busy, null>,
    request: () => Promise<{ status: string }>,
    title: string,
    note: (result: { status: string }) => string,
  ) {
    if (busy !== null) return;
    setBusy(action);
    setError(null);
    try {
      const result = await withNetworkGuard(request);
      setAccepted({ title, note: note(result) });
      setConfirm(null);
      void queryClient.invalidateQueries({ queryKey: ['environment', id] });
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
    } catch (err) {
      setError(err);
    } finally {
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
          ? '控制面返回 running。'
          : `控制面返回 ${result.status}；准备期间页面自动刷新。`,
    );
  }

  async function onRelease() {
    await accept(
      'release',
      () => releaseContainer(id),
      '释放已受理',
      () => '副本将缩到 0；对象与 PVC 保留。',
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
    if (busy !== null) return;
    setBusy('purge');
    setError(null);
    try {
      await withNetworkGuard(() => purgeContainer(id));
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
      queryClient.removeQueries({ queryKey: ['environment', id] });
      navigate('/environments', { replace: true });
    } catch (err) {
      setError(err);
      setBusy(null);
    }
  }

  const transient = detail?.status === 'creating' || detail?.status === 'deleting';
  const primary =
    detail?.status === 'running' && detail.paseoUrl
      ? { href: detail.paseoUrl }
      : detail?.status === 'released'
        ? { wake: true }
        : null;

  return (
    <div className="page env-detail">
      <div>
        <Link className="back-link" to="/environments">
          <Icon name="arrow-left" size={14} /> 环境
        </Link>
      </div>

      <div className="env-identity">
        <div className="env-identity-main">
          <div className="env-title-row">
            <h2>{detail?.name ?? id}</h2>
            {detail ? <StatusBadge value={detail.status} /> : null}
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
            {detail ? <span>{detail.framework}</span> : null}
            {detail ? <AgentsInline detail={detail} /> : null}
            {detail ? <span>期望配置 v{detail.version}</span> : null}
          </div>
        </div>
        <div className="env-identity-actions">
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void detailQuery.refetch()}
            disabled={detailQuery.isFetching}
            title="刷新详情"
          >
            <Icon name="refresh" size={14} className={detailQuery.isFetching ? 'spin' : undefined} /> 刷新
          </button>
          {primary && 'href' in primary ? (
            <a className="btn btn-primary" href={primary.href} target="_blank" rel="noreferrer">
              打开 Paseo <Icon name="arrow-right" size={14} />
            </a>
          ) : null}
          {primary && 'wake' in primary ? (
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

      <ErrorBanner error={error ?? detailQuery.error} />
      {accepted !== null ? (
        <InfoBanner title={accepted.title}>
          <div>{accepted.note}</div>
        </InfoBanner>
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
              <Overview detail={detail} busy={busy} onAsk={setConfirm} onWake={() => void onWake()} />
              <ExpectedConfigCard id={id} />
            </>
          ) : null}
          {tab === 'agents' ? <AgentsTab detail={detail} /> : null}
          {tab === 'runtime' ? <RuntimeTab detail={detail} /> : null}
          {tab === 'diagnostics' ? <DiagnosticsTab id={id} detail={detail} /> : null}
          {tab === 'maintenance' ? <MaintenanceTab detail={detail} /> : null}
        </div>
      )}

      {confirm !== null && detail !== undefined ? (
        <ConfirmDialog
          action={confirm}
          detail={detail}
          busy={busy !== null}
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
    <span className="env-agent-list">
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
  const canWake = detail.status === 'released';
  const canRestart = detail.status === 'running';
  const canRelease =
    detail.status !== 'creating' && detail.status !== 'released' && detail.status !== 'deleting';
  const canPurge = detail.status === 'released';
  return (
    <>
      <section className="card">
        <div className="section-head">
          <h3>摘要</h3>
        </div>
        <div className="env-facts">
          <Field label="生命周期">
            <StatusBadge value={detail.status} />
          </Field>
          <Field label="Agents">
            {detail.agents && detail.agents.length > 0 ? detail.agents.join(' + ') : '—'}
          </Field>
          <Field label="失败原因">{detail.failureReason ? statusLabel(detail.failureReason) : '—'}</Field>
          <Field label="原生入口">
            {detail.paseoUrl ? (
              <a href={detail.paseoUrl} target="_blank" rel="noreferrer">
                打开 Paseo
              </a>
            ) : (
              <span className="muted">未配置入口</span>
            )}
          </Field>
        </div>
      </section>

      <section className="card">
        <div className="section-head">
          <h3>生命周期</h3>
          <span className="muted">重启或释放会中断在途会话；删除不可逆。</span>
        </div>
        <div className="env-lifecycle-group">
          <div className="env-actions">
            <button type="button" className="btn" onClick={onWake} disabled={!canWake || busy !== null}>
              <Icon name="power" size={14} /> 唤醒
            </button>
            <button
              type="button"
              className="btn"
              onClick={() => onAsk('restart')}
              disabled={!canRestart || busy !== null}
            >
              <Icon name="refresh" size={14} /> 重启
            </button>
            <button
              type="button"
              className="btn"
              onClick={() => onAsk('release')}
              disabled={!canRelease || busy !== null}
            >
              <Icon name="power" size={14} /> 释放
            </button>
          </div>
        </div>
        <div className="env-lifecycle-group">
          <div className="env-actions">
            <button
              type="button"
              className="btn btn-danger"
              onClick={() => onAsk('purge')}
              disabled={!canPurge || busy !== null}
            >
              <Icon name="trash" size={14} /> 永久删除
            </button>
            <span className="muted">{canPurge ? '删除不可恢复。' : '仅在已释放后可用。'}</span>
          </div>
        </div>
      </section>
    </>
  );
}

function AgentsTab({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const combination = detail.resident?.combination;
  return (
    <>
      <section className="card">
        <div className="section-head">
          <h3>运行组合</h3>
        </div>
        <div className="env-facts">
          <Field label="实际 Agents">
            {detail.agents && detail.agents.length > 0 ? detail.agents.join(' + ') : '—'}
          </Field>
          <Field label="固定组合">
            {combination ? Object.keys(combination.agents).join(' + ') || '—' : '旧实例未切换'}
          </Field>
          <Field label="基座">
            {combination ? `${combination.base.repository}@${combination.base.tag}` : '—'}
          </Field>
          <Field label="OMP 快照">
            {detail.omp ? `${detail.omp.configId} · v${detail.omp.version}` : '—'}
          </Field>
        </div>
        {detail.omp ? (
          <details className="env-disclosure">
            <summary>OMP 快照校验信息</summary>
            <div className="env-disclosure-body">
              <Field label="应用时间（UTC）">
                <span className="mono">{detail.omp.appliedAt}</span>
              </Field>
              <Field label="config SHA-256">
                <span className="mono">{detail.omp.configSHA256}</span>
              </Field>
              <Field label="models SHA-256">
                <span className="mono">{detail.omp.modelsSHA256}</span>
              </Field>
            </div>
          </details>
        ) : null}
      </section>
      <OmpApplyPanel detail={detail} />
    </>
  );
}

function RuntimeTab({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const runtime = detail.runtime;
  return (
    <>
      <section className="card">
        <div className="section-head">
          <h3>IPC 通道</h3>
          <span className="muted">healthy 只表示控制面通道可用，不表示推理可用。</span>
        </div>
        {runtime ? (
          <div className="env-facts">
            <Field label="状态">
              <StatusBadge value={runtime.state} />
            </Field>
            <Field label="传输">{runtime.transport}</Field>
            <Field label="运行实例">
              <span className="mono">{runtime.runtimeInstanceId ?? '—'}</span>
            </Field>
            <Field label="版本">{runtime.runtimeVersion ?? '—'}</Field>
            <Field label="Pod UID">
              <span className="mono">{runtime.podUID ?? '—'}</span>
            </Field>
            <Field label="最近心跳">{runtime.lastHeartbeatAt ?? '—'}</Field>
            <Field label="最近失败分类">
              {runtime.lastErrorClass ? statusLabel(runtime.lastErrorClass) : '—'}
            </Field>
          </div>
        ) : (
          <p className="muted">没有 IPC 快照（本地 stdio 形态或尚未注册）。</p>
        )}
      </section>

      <section className="card">
        <div className="section-head">
          <h3>原生入口</h3>
        </div>
        {detail.paseoUrl ? (
          <>
            <div className="env-native-host">
              <span className="mono">{detail.paseoUrl}</span>
              {detail.status === 'running' ? (
                <a
                  className="btn btn-small btn-primary"
                  href={detail.paseoUrl}
                  target="_blank"
                  rel="noreferrer"
                >
                  打开 Paseo <Icon name="arrow-right" size={13} />
                </a>
              ) : (
                <span className="muted">running 后可打开</span>
              )}
            </div>
            <p className="muted">Paseo 与模型交互需在原生端验证；控制面不管理会话。</p>
          </>
        ) : (
          <p className="muted">部署未配置 Paseo 入口。控制面不推测外部地址。</p>
        )}
      </section>
    </>
  );
}

function DiagnosticsTab({ id, detail }: { id: string; detail: Schemas['ContainerDetail'] }) {
  const [tailInput, setTailInput] = useState('200');
  const [tail, setTail] = useState<number | null>(null);
  const [auto, setAuto] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const logsQuery = useQuery({
    queryKey: ['environment-logs', id, tail],
    queryFn: () => withNetworkGuard(() => getContainerLogs(id, tail ?? 200)),
    enabled: tail !== null,
    retry: false,
    refetchInterval: auto && tail !== null ? 30000 : false,
    refetchIntervalInBackground: false,
  });

  function loadLogs() {
    const value = Number(tailInput);
    if (!Number.isInteger(value) || value < 1 || value > 10000) {
      setFormError('tail 必须是 1–10000 的整数。');
      return;
    }
    setFormError(null);
    if (value === tail) void logsQuery.refetch();
    else setTail(value);
  }

  return (
    <>
      <section className="card">
        <div className="section-head">
          <h3>日志</h3>
          <span className="muted">按 tail 拉取；自动刷新只在页面可见时运行。</span>
        </div>
        <form
          className="env-log-toolbar"
          onSubmit={(event) => {
            event.preventDefault();
            loadLogs();
          }}
        >
          <label className="env-inline-note">
            tail
            <input
              type="number"
              min={1}
              max={10000}
              value={tailInput}
              onChange={(event) => setTailInput(event.target.value)}
              aria-label="日志行数"
            />
          </label>
          <button type="submit" className="btn btn-small" disabled={logsQuery.isFetching}>
            <Icon name="refresh" size={14} className={logsQuery.isFetching ? 'spin' : undefined} />
            {logsQuery.isFetching ? '读取中…' : tail === null ? '读取日志' : '刷新日志'}
          </button>
          <label className="confirm-check">
            <input type="checkbox" checked={auto} onChange={(event) => setAuto(event.target.checked)} /> 每 30
            秒
          </label>
          {formError !== null ? <span className="env-form-error">{formError}</span> : null}
        </form>
        <ErrorBanner error={logsQuery.error} />
        {logsQuery.data !== undefined ? (
          <pre className="env-log">{logsQuery.data === '' ? '（空日志）' : logsQuery.data}</pre>
        ) : (
          <p className="muted">尚未读取。</p>
        )}
      </section>

      <section className="card">
        <div className="section-head">
          <h3>资源事实</h3>
        </div>
        <p className="muted">仅在需要核对对象、卷与身份时展开；不参与日常操作。</p>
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

function MaintenanceTab({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const queryClient = useQueryClient();
  const [busy, setBusy] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [ompConfigId, setOmpConfigId] = useState('');
  const resident = detail.resident;
  const maintenance = resident?.combination === undefined;
  const pending = useRef<{
    revision: number;
    maintenance: boolean;
    ompConfigId?: string;
    key: string;
  } | null>(null);
  const ompQuery = useQuery({
    queryKey: ['omp', 'configs'],
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    retry: false,
  });

  async function collect() {
    setBusy(true);
    setError(null);
    try {
      await withNetworkGuard(() => collectResidentFacts(detail.id));
      setNotice('已登记可核实事实；未修改 Pod。');
      void queryClient.invalidateQueries({ queryKey: ['environment', detail.id] });
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function update() {
    if (busy) return;
    const operation = pending.current ?? {
      revision: detail.version,
      maintenance,
      ...(ompConfigId.trim() === '' ? {} : { ompConfigId }),
      key: crypto.randomUUID(),
    };
    pending.current = operation;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      await withNetworkGuard(() =>
        updateResidentCombination(
          detail.id,
          {
            revision: operation.revision,
            maintenance: operation.maintenance,
            ...(operation.ompConfigId === undefined ? {} : { ompConfigId: operation.ompConfigId }),
          },
          operation.key,
        ),
      );
      pending.current = null;
      setConfirmed(false);
      setOmpConfigId('');
      setNotice('完整目标已保存；后台按该目标替换，released 保持零副本。失败不自动回滚。');
      void queryClient.invalidateQueries({ queryKey: ['environment', detail.id] });
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
    } catch (err) {
      setError(err);
      // Admission rejections allow a corrected request; transport/server failures
      // may have committed, so retain the original payload and idempotency key.
      if (err instanceof ApiError && [400, 401, 403, 404, 409, 422].includes(err.status)) {
        pending.current = null;
        if (err.status === 409) {
          void queryClient.invalidateQueries({ queryKey: ['environment', detail.id] });
        }
      }
    } finally {
      setBusy(false);
    }
  }

  const ompConfigs: OmpConfigProfile[] = ompQuery.data ?? [];
  const blocked =
    !['running', 'released', 'failed'].includes(detail.status) || (maintenance && !resident?.legacyFacts);

  return (
    <section className="card">
      <div className="section-head">
        <h3>整组更新</h3>
        <span className="muted">目标固定为控制面最新完整候选。</span>
      </div>
      <ErrorBanner error={error} />
      {notice !== null ? <InfoBanner title="已保存目标">{notice}</InfoBanner> : null}
      {pending.current !== null && !busy ? (
        <InfoBanner title="更新结果未知">
          配置选择已锁定；重试将复用原请求参数与幂等键，不会创建新的更新。
        </InfoBanner>
      ) : null}

      <div className="env-facts">
        <Field label="当前组合">
          {resident?.combination
            ? Object.entries(resident.combination.agents)
                .map(([name, image]) => `${name}@${image.tag}`)
                .join(' · ') || '—'
            : '旧实例未切换'}
        </Field>
        <Field label="期望 revision">{detail.version}</Field>
        <Field label="可操作状态">{statusLabel(detail.status)}</Field>
      </div>

      {maintenance ? (
        <div className="env-lifecycle-group">
          <p className="muted">
            旧实例缺少拆分组合。先采集并核实资源事实，再执行显式维护切换；重启、唤醒不会自动替换。
          </p>
          <div className="row">
            <button type="button" className="btn btn-small" onClick={() => void collect()} disabled={busy}>
              <Icon name="download" size={14} /> 采集事实（不改 Pod）
            </button>
          </div>
          {!resident?.legacyFacts ? <p className="muted">没有可核实的旧实例事实，暂不能切换。</p> : null}
        </div>
      ) : null}

      <div className="form-field">
        <span>OMP 配置（可选）</span>
        {ompQuery.isPending ? <Loading label="读取 OMP 配置…" /> : null}
        {ompQuery.data ? (
          <SelectMenu
            ariaLabel="整组更新的 OMP 配置"
            disabled={busy || pending.current !== null}
            value={ompConfigId}
            onChange={setOmpConfigId}
            placeholder={
              detail.omp === undefined ? '不选择（保持当前集合）' : `保持当前快照（${detail.omp.configId}）`
            }
            searchable
            searchPlaceholder="搜索名称或 ID"
            options={[
              detail.omp === undefined
                ? { value: '', label: '不选择（保持当前集合，不加装 OMP）' }
                : {
                    value: '',
                    label: `保持当前快照（${detail.omp.configId}）`,
                    note: `v${detail.omp.version}`,
                  },
              ...ompConfigs.map((config) => ({
                value: config.id,
                label: `${config.name}（${config.id}）`,
                note: `v${config.version}`,
              })),
            ]}
          />
        ) : null}
        <span className="muted">选择配置会固定该版内容；Codex-only 实例由此加装 OMP。</span>
      </div>

      <label className="confirm-check">
        <input
          type="checkbox"
          checked={confirmed}
          disabled={busy}
          onChange={(event) => setConfirmed(event.target.checked)}
        />
        接受维护窗口内的中断、运行内容变化及无自动回滚。
      </label>
      <div className="row">
        <button
          type="button"
          className="btn btn-danger"
          onClick={() => void update()}
          disabled={busy || !confirmed || blocked}
        >
          <Icon name={busy ? 'refresh' : 'refresh'} size={14} className={busy ? 'spin' : undefined} />
          {pending.current ? '重试同一次更新' : maintenance ? '维护切换到拆分组合' : '更新整组'}
        </button>
      </div>
    </section>
  );
}

function ExpectedConfigCard({ id }: { id: string }) {
  const queryClient = useQueryClient();
  const [draft, setDraft] = useState<{ text: string; version: number } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const configQuery = useQuery({
    queryKey: ['environment-config', id],
    queryFn: () => withNetworkGuard(() => getContainerConfig(id)),
    retry: false,
  });
  const current = configQuery.data;
  const text = draft?.text ?? (current?.config == null ? '' : JSON.stringify(current.config, null, 2));
  useUnsavedChanges(draft !== null);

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
      setNotice(`已保存期望配置（v${result.version}）；下次激活才在环境内生效。`);
      await queryClient.invalidateQueries({ queryKey: ['environment-config', id] });
      setDraft(null);
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        await queryClient.invalidateQueries({ queryKey: ['environment-config', id] });
        setFormError('版本已过期，草稿已保留；请复制修改内容后重新打开编辑页。');
      } else {
        setError(err);
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>期望配置</h3>
          <span className="muted">revision {draft?.version ?? current?.version ?? '—'}；保存只写期望态。</span>
        </div>
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={() => void configQuery.refetch()}
          disabled={configQuery.isFetching}
        >
          <Icon name="refresh" size={14} className={configQuery.isFetching ? 'spin' : undefined} /> 刷新
        </button>
      </div>
      <ErrorBanner error={error ?? configQuery.error} />
      {configQuery.isPending ? <Loading label="读取期望配置…" /> : null}
      {current ? (
        <div className="stack">
          <YamlEditor
            value={text}
            onChange={(value) => {
              setDraft({ text: value, version: draft?.version ?? current.version });
              setFormError(null);
            }}
            readOnly={busy}
            ariaLabel="期望配置 YAML"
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
              {busy ? '保存中…' : '保存期望配置'}
            </button>
            <span className="muted">下次激活生效，不会即时应用。</span>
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
  onCancel,
  onConfirm,
}: {
  action: ConfirmAction;
  detail: Schemas['ContainerDetail'];
  busy: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const title = action === 'restart' ? '重启环境' : action === 'release' ? '释放环境' : '永久删除环境';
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
