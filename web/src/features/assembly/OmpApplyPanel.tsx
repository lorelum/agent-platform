import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { withNetworkGuard } from '../../api/client';
import type { OmpApplyStatus } from './agentconfig/api';
import { applyContainerOmpConfig, getContainerOmpConfigStatus, listOmpConfigs } from './agentconfig/api';
import { ErrorBanner, Icon, Loading, SelectMenu, StatusBadge } from '../../shared/ui';
import { NativeApplyEvidence } from './NativeApplyEvidence';
import { useAssemblyFeedback } from './AssemblyFeedback';
import '../environments/environments.css';

// The shell tracks accepted operations after the dialog or route closes.
export function OmpApplyPanel({
  detail,
  lockedConfigId,
  onAccepted,
  onBusyChange,
}: {
  detail: Schemas['ContainerDetail'];
  /** 从 OMP 配置页进入时固定配置；详情页不传，允许保持当前快照。 */
  lockedConfigId?: string;
  onAccepted?: () => void;
  onBusyChange?: (busy: boolean) => void;
}) {
  const feedback = useAssemblyFeedback();
  const processing = feedback.pending(detail.id);
  const tracking = feedback.pending(detail.id, 'omp');
  const [configId, setConfigId] = useState(lockedConfigId ?? '');
  const [operationId, setOperationId] = useState<string>();
  const [confirmed, setConfirmed] = useState(false);
  const [editing, setEditing] = useState(false);
  const showForm = !!lockedConfigId || editing;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const configsQuery = useQuery({
    queryKey: ['omp', 'configs'],
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    enabled: !lockedConfigId && editing,
    retry: false,
  });

  const statusQuery = useQuery({
    queryKey: ['omp-apply', detail.id, operationId ?? 'latest'],
    queryFn: () => withNetworkGuard(() => getContainerOmpConfigStatus(detail.id, operationId)),
    enabled: !tracking,
    retry: false,
    refetchInterval: (query) => query.state.data?.status === 'applying' ? 2000 : false,
  });

  const status: OmpApplyStatus | undefined = tracking ? undefined : statusQuery.data;
  const ompInstalled = detail.omp !== undefined || detail.resident?.combination?.agents.omp !== undefined;
  const hasSnapshot = detail.omp !== undefined || configId !== '';
  const canApply = detail.status === 'running' && ompInstalled && hasSnapshot;

  async function onApply() {
    if (busy || processing) return;
    setBusy(true);
    onBusyChange?.(true);
    setError(null);
    try {
      const receipt = await withNetworkGuard(() =>
        applyContainerOmpConfig(detail.id, lockedConfigId ?? (configId === '' ? undefined : configId)),
      );
      feedback.track({ kind: 'omp', workerId: detail.id, workerName: detail.name, operationId: receipt.operationId });
      setOperationId(receipt.operationId);
      setConfirmed(false);
      setEditing(false);
      onAccepted?.();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      onBusyChange?.(false);
    }
  }

  return (
    <section className={lockedConfigId ? 'stack' : 'card env-apply'}>
      <div className="section-head">
        <h3>{lockedConfigId ? detail.name : 'OMP 配置'}</h3>
        <div className="row">
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={() => void statusQuery.refetch()}
          disabled={tracking || statusQuery.isFetching}
        >
          <Icon name="refresh" size={14} className={statusQuery.isFetching ? 'spin' : undefined} /> 刷新状态
        </button>
        {!lockedConfigId && <button type="button" className="btn btn-small" aria-expanded={editing} disabled={busy}
          onClick={() => { setEditing(!editing); setConfirmed(false); setConfigId(''); }}>
          {editing ? '收起配置' : '调整配置'}
        </button>}
        </div>
      </div>

      <ErrorBanner error={error ?? (tracking ? null : statusQuery.error)} />

      <div className="omp-snapshot-summary">
        <div className="omp-snapshot-identity">
          <span className="resource-meta">已受理快照</span>
          {detail.omp ? <strong>{detail.omp.configId} · v{detail.omp.version}</strong> : <span>暂无快照</span>}
        </div>
        <div className="env-stage">
            {tracking ? (
              <span className="muted">已保存快照，等待文件投影与 Paseo 证据</span>
            ) : statusQuery.isPending ? (
              <span className="muted">读取中…</span>
            ) : status ? (
              status.status === 'activated' ? <span>处理完成</span> : <StatusBadge value={status.status} />
            ) : (
              <span className="muted">—</span>
            )}
            {status?.ompConfigId && (status.ompConfigId !== detail.omp?.configId || status.version !== detail.omp?.version) ? (
              <span className="mono muted">
                {status.ompConfigId} · v{status.version}
              </span>
            ) : null}
        </div>
      </div>
      {(detail.omp || status?.at || status?.operationId) && showForm && <div className="resource-meta">
        {detail.omp && <>快照应用于 {new Date(detail.omp.appliedAt).toLocaleString()}</>}
        {status?.at && <> · 状态记录 {status.at}（UTC）</>}
        {status?.operationId && <> · 操作 <code>{status.operationId}</code></>}
      </div>}
        {status?.failedReason ? <p className="env-warning-line">{status.failedReason}</p> : null}
        {status?.result ? (
          <NativeApplyEvidence result={status.result} />
        ) : status?.status === 'applying' ? (
          <Loading label="等待文件、目录与逐会话 reload 证据…" />
        ) : null}

      {showForm && <>
      {!lockedConfigId ? (
        <div className="form-field">
          <span>目标配置</span>
          {configsQuery.isPending ? <Loading label="读取 OMP 配置…" /> : null}
          {configsQuery.isError && <><ErrorBanner error={configsQuery.error} /><button type="button" className="btn btn-small" onClick={() => void configsQuery.refetch()}>重新读取配置</button></>}
          {configsQuery.data ? (
            <SelectMenu
              ariaLabel="选择 OMP 配置"
              value={configId}
              disabled={busy}
              onChange={(value) => {
                setConfigId(value);
                setConfirmed(false);
              }}
              placeholder={detail.omp !== undefined ? `保持当前快照（${detail.omp.configId}）` : '选择配置'}
              searchable
              searchPlaceholder="搜索名称或 ID"
              options={[
                ...(detail.omp !== undefined
                  ? [
                      {
                        value: '',
                        label: `保持当前快照（${detail.omp.configId}）`,
                        note: `v${detail.omp.version}`,
                      },
                    ]
                  : []),
                ...configsQuery.data.map((config) => ({
                  value: config.id,
                  label: `${config.name}（${config.id}）`,
                  note: `v${config.version}`,
                })),
              ]}
            />
          ) : null}
        </div>
      ) : null}

      {!ompInstalled ? (
        <p className="env-warning-line">该环境未安装 OMP。</p>
      ) : null}
      {detail.status !== 'running' ? (
        <p className="env-warning-line">
          {detail.status === 'released' ? '请先唤醒环境。' : '环境运行后才能应用配置。'}
        </p>
      ) : null}
      {canApply ? (
        <>
          <label className="confirm-check">
            <input
              type="checkbox"
              checked={confirmed}
              disabled={busy}
              onChange={(event) => setConfirmed(event.target.checked)}
            />
            确认应用配置并请求刷新正在运行的空闲会话。停止的会话保持停止。
          </label>
          <div className="row">
            <button
              type="button"
              className={lockedConfigId ? 'btn btn-primary' : 'btn'}
              onClick={() => void onApply()}
              disabled={busy || processing || !confirmed}
            >
              <Icon name={busy ? 'refresh' : 'power'} size={14} className={busy ? 'spin' : undefined} />
              {busy ? '提交中…' : processing ? '后台处理中' : '应用配置'}
            </button>
          </div>
        </>
      ) : null}
      </>}
    </section>
  );
}
