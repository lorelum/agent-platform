import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { withNetworkGuard } from '../../api/client';
import type { OmpApplyStatus } from './agentconfig/api';
import { applyContainerOmpConfig, getContainerOmpConfigStatus, listOmpConfigs } from './agentconfig/api';
import { ErrorBanner, Field, Icon, Loading, SelectMenu, StatusBadge } from '../../shared/ui';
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
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const configsQuery = useQuery({
    queryKey: ['omp', 'configs'],
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    enabled: lockedConfigId === undefined,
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
      onAccepted?.();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      onBusyChange?.(false);
    }
  }

  return (
    <section className="card env-apply">
      <div className="section-head">
        <div>
          <h3>OMP 配置</h3>
        </div>
        <button
          type="button"
          className="btn btn-ghost btn-small"
          onClick={() => void statusQuery.refetch()}
          disabled={tracking || statusQuery.isFetching}
        >
          <Icon name="refresh" size={14} className={statusQuery.isFetching ? 'spin' : undefined} /> 刷新状态
        </button>
      </div>

      <ErrorBanner error={error ?? (tracking ? null : statusQuery.error)} />

      {detail.omp !== undefined ? (
        <div className="omp-snapshot-facts">
          <Field label="已受理快照">
            <span className="mono">{detail.omp.configId}</span>
          </Field>
          <Field label="快照版本">{detail.omp.version}</Field>
          <Field label="应用时间">{new Date(detail.omp.appliedAt).toLocaleString()}</Field>
        </div>
      ) : null}

      <div className="env-apply-result">
        <div className="env-stage-grid">
          <div className="env-stage">
            <span className="muted">状态</span>
            {tracking ? (
              <span className="muted">已保存快照，等待文件投影与 Paseo 证据</span>
            ) : statusQuery.isPending ? (
              <span className="muted">读取中…</span>
            ) : status ? (
              status.status === 'activated' ? <span>处理完成</span> : <StatusBadge value={status.status} />
            ) : (
              <span className="muted">—</span>
            )}
            {status?.ompConfigId ? (
              <span className="mono muted">
                {status.ompConfigId} · v{status.version}
              </span>
            ) : null}
          </div>
          {status?.at ? (
            <div className="env-stage">
              <span className="muted">记录时间</span>
              <span>{status.at}（UTC）</span>
            </div>
          ) : null}
          {status?.operationId ? (
            <div className="env-stage">
              <span className="muted">关联操作</span>
              <span className="mono">{status.operationId}</span>
            </div>
          ) : null}
        </div>
        {status?.failedReason ? <p className="env-warning-line">{status.failedReason}</p> : null}
        {status?.result ? (
          <NativeApplyEvidence result={status.result} />
        ) : status?.status === 'applying' ? (
          <Loading label="等待文件、目录与逐会话 reload 证据…" />
        ) : null}
      </div>

      {!lockedConfigId ? (
        <div className="form-field">
          <span>目标配置</span>
          {configsQuery.isPending ? <Loading label="读取 OMP 配置…" /> : null}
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
              className="btn"
              onClick={() => void onApply()}
              disabled={busy || processing || !confirmed}
            >
              <Icon name={busy ? 'refresh' : 'power'} size={14} className={busy ? 'spin' : undefined} />
              {busy ? '提交中…' : processing ? '后台处理中' : '应用配置'}
            </button>
          </div>
        </>
      ) : null}
    </section>
  );
}
