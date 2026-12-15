import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import type { OmpApplyStatus } from './api';
import { applyContainerOmpConfig, getContainerOmpConfigStatus, listOmpConfigs } from './api';
import { StatusBadge } from '@/components/Badge';
import { ErrorBanner } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Field, Loading, SectionCard } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { NativeApplyEvidence } from '@/features/agent-config/NativeApplyEvidence';
import { useAssemblyFeedback } from '@/app/AssemblyFeedback';

// The shell tracks accepted operations after the dialog or route closes.
export function OmpApplyPanel({
  detail,
  lockedConfigId,
  onAccepted,
  onCancel,
  onBusyChange,
}: {
  detail: Schemas['ContainerDetail'];
  /** 从 OMP 配置页进入时固定配置；详情页不传，允许保持当前快照。 */
  lockedConfigId?: string;
  onAccepted?: () => void;
  onCancel?: () => void;
  onBusyChange?: (busy: boolean) => void;
}) {
  const feedback = useAssemblyFeedback();
  const processing = feedback.pending(detail.id);
  const tracking = feedback.pending(detail.id, 'omp');
  const [configId, setConfigId] = useState(lockedConfigId ?? '');
  const [operationId, setOperationId] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const configsQuery = useQuery({
    queryKey: ['omp', 'configs'],
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    enabled: !lockedConfigId,
    retry: false,
  });

  const statusQuery = useQuery({
    queryKey: ['omp-apply', detail.id, operationId ?? 'latest'],
    queryFn: () => withNetworkGuard(() => getContainerOmpConfigStatus(detail.id, operationId)),
    enabled: !tracking,
    retry: false,
    refetchInterval: (query) => (query.state.data?.status === 'applying' ? 2000 : false),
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
      onAccepted?.();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      onBusyChange?.(false);
    }
  }

  const headerActions = (
    <button
      type="button"
      className="btn btn-ghost btn-small"
      onClick={() => void statusQuery.refetch()}
      disabled={tracking || statusQuery.isFetching}
    >
      <Icon name="refresh" size={14} className={statusQuery.isFetching ? 'spin' : undefined} /> 刷新状态
    </button>
  );

  const body = (
    <div className="stack">
      <ErrorBanner error={error ?? (tracking ? null : statusQuery.error)} />

      <div className="card-subtle stack-sm">
        <div className="kv-grid">
          <Field label="已受理快照">
            {detail.omp ? (
              <strong>
                {detail.omp.configId} · v{detail.omp.version}
              </strong>
            ) : (
              <span className="muted">暂无快照</span>
            )}
          </Field>
          <Field label="应用状态">
            {tracking ? (
              <span className="muted">已保存快照，等待文件投影与 Paseo 证据</span>
            ) : statusQuery.isPending ? (
              <span className="muted">读取中…</span>
            ) : status ? (
              status.status === 'activated' ? (
                <span className="badge badge-ok">
                  <span className="badge-dot" aria-hidden="true" />
                  处理完成
                </span>
              ) : (
                <StatusBadge value={status.status} />
              )
            ) : (
              <span className="muted">—</span>
            )}
            {status?.ompConfigId &&
            (status.ompConfigId !== detail.omp?.configId || status.version !== detail.omp?.version) ? (
              <span className="mono muted small">
                {status.ompConfigId} · v{status.version}
              </span>
            ) : null}
          </Field>
        </div>
        {detail.omp || status?.at || status?.operationId ? (
          <div className="muted small">
            {detail.omp ? <>快照应用于 {new Date(detail.omp.appliedAt).toLocaleString()}</> : null}
            {status?.at ? <> · 状态记录 {status.at}（UTC）</> : null}
            {status?.operationId ? (
              <>
                {' '}
                · 操作 <code>{status.operationId}</code>
              </>
            ) : null}
          </div>
        ) : null}
      </div>

      {status?.failedReason ? <p className="muted small">{status.failedReason}</p> : null}
      {status?.result ? (
        <NativeApplyEvidence result={status.result} />
      ) : status?.status === 'applying' ? (
        <Loading label="等待文件、目录与逐会话 reload 证据…" />
      ) : null}

      <>
        {!lockedConfigId ? (
            <FormField label="目标配置">
              {configsQuery.isPending ? <Loading label="读取 OMP 配置…" /> : null}
              {configsQuery.isError ? (
                <div className="stack-sm">
                  <ErrorBanner error={configsQuery.error} />
                  <div>
                    <button type="button" className="btn btn-small" onClick={() => void configsQuery.refetch()}>
                      重新读取配置
                    </button>
                  </div>
                </div>
              ) : null}
              {configsQuery.data ? (
                <SelectMenu
                  ariaLabel="选择 OMP 配置"
                  value={configId}
                  disabled={busy}
                  onChange={(value) => {
                    setConfigId(value);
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
            </FormField>
          ) : null}

          {!ompInstalled ? <p className="muted small">该环境未安装 OMP。</p> : null}
          {detail.status !== 'running' ? (
            <p className="muted small">
              {detail.status === 'released' ? '请先唤醒环境。' : '环境运行后才能应用配置。'}
            </p>
          ) : null}
          {canApply ? (
            <div className={lockedConfigId ? 'dialog-actions' : 'row'}>
              {lockedConfigId && onCancel ? (
                <button type="button" className="btn" onClick={onCancel} disabled={busy}>
                  取消
                </button>
              ) : null}
              <button
                type="button"
                className="btn btn-primary"
                onClick={() => void onApply()}
                disabled={busy || processing}
              >
                <Icon name={busy ? 'refresh' : 'power'} size={14} className={busy ? 'spin' : undefined} />
                {busy ? '提交中…' : processing ? '后台处理中' : '应用配置'}
              </button>
            </div>
          ) : lockedConfigId && onCancel ? (
            <div className="dialog-actions">
              <button type="button" className="btn" onClick={onCancel} disabled={busy}>
                关闭
              </button>
            </div>
          ) : null}
      </>
    </div>
  );

  if (lockedConfigId) {
    return (
      <section className="stack">
        <div className="section-head">
          <h3>{detail.name}</h3>
          <div className="row">{headerActions}</div>
        </div>
        {body}
      </section>
    );
  }

  return (
    <SectionCard title="OMP 配置" actions={headerActions}>
      {body}
    </SectionCard>
  );
}
