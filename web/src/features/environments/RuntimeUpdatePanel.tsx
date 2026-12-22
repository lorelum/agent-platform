import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { ApiError, apiGet, apiSend } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Loading } from '@/components/Layout';
import { ConfirmDialog } from '@/components/Overlay';

type Check = Schemas['ResidentUpdateCheck'];
const STATE_LABELS: Record<Schemas['ResidentObservation']['state'], string> = {
  accepted: '等待生效',
  updating: '正在更新',
  complete: '已就绪',
  failed: '更新失败',
  maintenance_required: '旧版布局，需维护',
  released: '目标版本已保存',
};
export const RUNTIME_OBSERVATION_REASONS: Record<string, string> = {
  scale_down_not_observed: '实例尚未完全停止',
  bridge_target_pending: '正在同步运行通道',
  image_pull_failed: '镜像拉取失败',
  crash_loop: '容器反复退出',
  container_exit: '容器异常退出',
  container_start_failed: '容器启动失败',
  pod_failed: '运行实例失败',
  progress_deadline_exceeded: '启动等待超时',
};
const REASONS = RUNTIME_OBSERVATION_REASONS;

export function useRuntimeObservation(
  detail: Pick<Schemas['ContainerDetail'], 'id' | 'status' | 'version'>,
  enabled = true,
) {
  const client = useQueryClient();
  const observation = useQuery({
    queryKey: ['resident-observation', detail.id, detail.version, detail.status],
    queryFn: async () => {
      const result = await apiGet<Schemas['ResidentObservation']>(`/v1/containers/${detail.id}/runtime-update-status`);
      if (result.revision !== detail.version) {
        void client.invalidateQueries({ queryKey: queryKeys.environments.detail(detail.id) });
      }
      return result;
    },
    enabled,
    retry: false,
    refetchOnWindowFocus: false,
    refetchInterval: ({ state }) => {
      const pending = state.data?.state === 'accepted' || state.data?.state === 'updating';
      if (!state.error) return pending ? 3000 : false;
      return (detail.status === 'creating' || pending) &&
        state.error instanceof ApiError &&
        state.error.code === 'RUNTIME_OBSERVATION_UNAVAILABLE'
        ? 3000
        : false;
    },
    refetchIntervalInBackground: false,
  });
  const actual = observation.data?.revision === detail.version ? observation.data : undefined;
  const observationLabel =
    actual?.state === 'accepted' && detail.status === 'creating'
      ? '等待运行资源就绪'
      : actual && STATE_LABELS[actual.state];
  const stateBadgeTone =
    actual?.state === 'complete'
      ? 'badge-ok'
      : actual?.state === 'failed'
        ? 'badge-error'
        : actual?.state === 'maintenance_required'
          ? 'badge-warn'
          : actual?.state === 'accepted' || actual?.state === 'updating'
            ? 'badge-info'
            : 'badge-neutral';
  return { observation, actual, observationLabel, stateBadgeTone };
}

export function RuntimeSummaryStrip({
  detail,
  onOpenDiagnostics,
}: {
  detail: Pick<Schemas['ContainerDetail'], 'id' | 'resident' | 'status' | 'version'>;
  onOpenDiagnostics: () => void;
}) {
  const combination = detail.resident?.combination;
  const { observation, actual, observationLabel, stateBadgeTone } = useRuntimeObservation(detail);
  const needsAttention = actual?.state === 'failed' || actual?.state === 'maintenance_required' || !combination;

  return (
    <section
      className={`card runtime-summary-strip${needsAttention ? ' is-warn' : ''}`}
      role="group"
      aria-label="运行版本"
    >
      <div className="runtime-summary-main">
        <span className="field-label" style={{ margin: 0 }}>运行版本</span>
        {combination?.base.tag ? (
          <span className="chip mono">{combination.base.tag}</span>
        ) : (
          <span className="chip">旧版布局</span>
        )}
        {actual ? (
          <span className={`badge ${stateBadgeTone}`}>
            <span className="badge-dot" aria-hidden="true" />
            {observationLabel}
            {actual.reason && REASONS[actual.reason]
              ? `：${REASONS[actual.reason]}`
              : actual.state === 'failed' && actual.reason
                ? `：${actual.reason}`
                : ''}
          </span>
        ) : observation.isPending ? (
          <span className="muted small">检查运行状态…</span>
        ) : null}
      </div>
      <button type="button" className="btn btn-ghost btn-small" onClick={onOpenDiagnostics}>
        检查更新与镜像详情
        <Icon name="chevron-right" size={14} />
      </button>
    </section>
  );
}

export function RuntimeUpdatePanel({
  detail,
}: {
  detail: Pick<Schemas['ContainerDetail'], 'id' | 'resident' | 'status' | 'version'>;
}) {
  const { id } = detail;
  const combination = detail.resident?.combination;
  const client = useQueryClient();
  const toast = useToast();
  const [request, setRequest] = useState<{
    path: string;
    body: { revision: number; target: Check['target']; mode?: 'force' };
    idempotencyKey: string;
    check: Check;
  } | null>(null);
  const [check, setCheck] = useState<Check | null>(null);
  const [forceTarget, setForceTarget] = useState<Check | null>(null);
  const [checking, setChecking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const { observation, actual, observationLabel, stateBadgeTone } = useRuntimeObservation(detail);
  const target = request?.check ?? check;
  const stale = !request && target?.revision !== detail.version;
  const maintenance = !combination || check?.maintenanceRequired;
  const impact = check?.preflight;
  const drainBlocked = impact?.releaseDrain === 'pending' || impact?.releaseDrain === 'unknown';
  const hasRuns = !!impact?.activeCustomRuns;
  const recovery = detail.status === 'failed' && check?.status === 'no_update';
  const canSubmit = !!impact && !stale && !maintenance && !drainBlocked &&
    (detail.status === 'running' || detail.status === 'released' || detail.status === 'failed') &&
    (check?.status === 'available' || recovery);
  const savedImages = combination ? Object.entries({ 基座: combination.base, ...combination.agents }) : [];
  const showSavedTarget = !actual || actual.pods.length === 0 || actual.pods.some((pod) => !pod.target);
  const compareLayout = showSavedTarget && !!actual?.pods.length;

  async function checkLatest(clearError = true) {
    setChecking(true);
    setCheck(null);
    if (clearError) setError(null);
    try {
      const result = await apiGet<Check>(`/v1/containers/${id}/runtime-update-check`);
      setCheck(result);
      if (result.revision !== detail.version) await client.invalidateQueries({ queryKey: queryKeys.environments.detail(id) });
    } catch (err) {
      setError(err);
    } finally {
      setChecking(false);
    }
  }

  async function update(force = false) {
    if (!target || (!request && !canSubmit)) return;
    setForceTarget(null);
    setBusy(true);
    setError(null);
    try {
      const pending = request ?? {
        path: `/v1/containers/${id}/runtime-update`,
        body: { revision: target.revision, target: target.target, ...(force ? { mode: 'force' as const } : {}) },
        idempotencyKey: crypto.randomUUID(),
        check: target,
      };
      setRequest(pending);
      await apiSend(pending.path, 'POST', pending.body, {
        headers: { 'Idempotency-Key': pending.idempotencyKey },
      });
      setRequest(null);
      setCheck(null);
      toast.success('已发起运行版本更新');
      await client.invalidateQueries({ queryKey: queryKeys.environments.detail(id) });
      void client.invalidateQueries({ queryKey: queryKeys.environments.runtimeUpdate(id) });
    } catch (err) {
      if (err instanceof ApiError && err.status >= 400 && err.status < 500) {
        setRequest(null);
        setCheck(null);
        setError(err);
        await client.invalidateQueries({ queryKey: queryKeys.environments.detail(id) });
        if (err.status === 409) await checkLatest(false);
      } else {
        setError(err);
      }
    } finally {
      setBusy(false);
    }
  }

  const checkBadgeTone = stale || maintenance ? 'badge-warn' : check?.status === 'no_update' ? 'badge-ok' : 'badge-info';

  return (
    <section className="card stack" role="group" aria-label="运行版本">
      <div className="section-head">
        <div className="row" style={{ gap: 10 }}>
          <h3 className="card-title">运行版本</h3>
          {actual ? (
            <span className={`badge ${stateBadgeTone}`}>
              <span className="badge-dot" aria-hidden="true" />
              {observationLabel}
              {actual.reason && REASONS[actual.reason]
                ? `：${REASONS[actual.reason]}`
                : actual.state === 'failed' && actual.reason
                  ? `：${actual.reason}`
                  : ''}
            </span>
          ) : null}
          {combination?.base.tag ? <span className="chip mono">{combination.base.tag}</span> : null}
        </div>
        <div className="row">
          {check ? (
            <span
              role="status"
              className={`badge ${checkBadgeTone}`}
              data-state={stale || maintenance ? 'warning' : check.status}
            >
              <Icon
                name={stale || maintenance ? 'alert' : check.status === 'no_update' ? 'check-circle' : 'external'}
                size={13}
              />
              {stale
                ? '需重新检查'
                : maintenance
                  ? '需维护'
                  : check.status === 'no_update'
                    ? '与登记候选一致'
                    : '有新候选'}{' '}
              · {check.target.base.tag}
            </span>
          ) : null}
          <button
            type="button"
            className="btn btn-ghost btn-small"
            disabled={observation.isFetching}
            onClick={() => void observation.refetch()}
          >
            <Icon name="refresh" size={13} className={observation.isFetching ? 'spin' : undefined} />
            刷新运行结果
          </button>
          <button
            type="button"
            className="btn btn-small"
            disabled={!combination || checking || busy || !!request}
            onClick={() => void checkLatest()}
          >
            {checking ? '检查中…' : '检查更新'}
          </button>
          {request || canSubmit ? (
            <ActionButton
              variant={!request && hasRuns ? 'danger' : 'default'}
              size="small"
              label={request ? '重试原更新' : hasRuns ? '强制更新…' : recovery ? '重试恢复' : '更新到登记候选'}
              busyLabel="更新中…"
              disabled={busy || checking || stale}
              busy={busy}
              onClick={() => !request && hasRuns ? setForceTarget(check) : void update()}
            />
          ) : null}
        </div>
      </div>

      {request ? (
        <p className="muted small">前次{request.body.mode === 'force' ? '强制' : ''}更新结果未确认，将以原目标、模式和操作键重试。</p>
      ) : impact && !stale ? (
        <div className="stack-sm" aria-label="更新影响">
          {impact.imageChanges.map(({ component, from, to }) => (
            <div className="small" key={component} style={{ overflowWrap: 'anywhere' }}>
              <strong>{component === 'base' ? '基座' : component}</strong>：<code>{from}</code> → <code>{to}</code>
            </div>
          ))}
          {drainBlocked ? (
            <FeedbackBanner tone="warning">
              {impact.releaseDrain === 'pending' ? '实例尚未完全停止。' : '无法确认实例已完全停止。'}请稍后重新检查，暂不能更新。
            </FeedbackBanner>
          ) : (
            <p className="small">
              {impact.releaseDrain === 'drained' ? '实例已停止，保存目标不会唤醒实例。'
                : impact.podReplacement === null ? '无法确认是否会替换当前 Pod。'
                : impact.podReplacement ? '更新将替换当前 Pod。' : '预计不替换当前 Pod。'}
            </p>
          )}
          <p className="small">未完成的 Custom Run：{impact.activeCustomRuns}。无法确认原生会话和终端是否空闲。</p>
          {canSubmit ? (
            <FeedbackBanner tone="warning">
              {hasRuns ? '存在未完成任务，默认阻止更新。' : ''}
              换 Pod 会中断进程和终端。工作区和持久卷会保留，未持久化的手装软件和个人配置会丢失。
            </FeedbackBanner>
          ) : null}
          {forceTarget === check && canSubmit && hasRuns ? (
            <ConfirmDialog
              title="仍要强制更新？"
              description={`当前有 ${impact.activeCustomRuns} 个未完成的 Custom Run。更新可能中断这些任务，受理时将记录操作者和实际任务数。`}
              confirmLabel="确认强制更新"
              onConfirm={() => update(true)}
              onCancel={() => setForceTarget(null)}
            />
          ) : null}
        </div>
      ) : null}
      <ErrorBanner error={error} />
      <ErrorBanner error={observation.error} />
      {observation.isPending ? <Loading /> : null}

      <div
        className={`${compareLayout ? 'env-two-col' : 'stack-sm'} runtime-image-scroll`}
        aria-label="运行镜像"
        data-compare={compareLayout}
      >
        {showSavedTarget ? (
          <div className="runtime-image-panel">
            <div className="runtime-image-head">
              <span className="field-label">目标镜像</span>
            </div>
            {combination ? (
              <dl className="runtime-image-list">
                {savedImages.map(([name, image]) =>
                  image ? (
                    <div key={name} className="runtime-image-row">
                      <dt>
                        <span className="chip">{name}</span>
                      </dt>
                      <dd className="mono">{image.repository}:{image.tag}</dd>
                    </div>
                  ) : null,
                )}
              </dl>
            ) : (
              <p className="muted small" style={{ padding: '10px 14px' }}>旧布局，无拆分目标</p>
            )}
          </div>
        ) : null}

        {actual?.pods.map((pod) => {
          const flags = [
            !pod.ready && '未就绪',
            !pod.target && '非目标镜像',
            !pod.initialized && '初始化中',
            pod.terminating && '终止中',
          ]
            .filter(Boolean)
            .join(' · ');
          return (
            <div key={pod.uid} className="runtime-image-panel">
              <div className="runtime-image-head">
                <div className="row" style={{ gap: 8 }}>
                  <span className="field-label">运行实例</span>
                  <code className="mono small" title={pod.uid} style={{ overflowWrap: 'anywhere' }}>
                    {pod.name}
                  </code>
                </div>
                {flags ? <span className="badge badge-warn">{flags}</span> : null}
              </div>
              <dl className="runtime-image-list">
                {Object.entries(pod.images).map(([name, image]) => (
                  <div key={name} className="runtime-image-row">
                    <dt>
                      <span className="chip">{name}</span>
                    </dt>
                    <dd className="mono">{image}</dd>
                  </div>
                ))}
              </dl>
            </div>
          );
        })}
      </div>

      {maintenance ? (
        <FeedbackBanner tone="warning">
          {!combination
            ? '一体式布局已停止支持迁移、更新与恢复；原数据和身份不会自动删除。'
            : '资源事实不完整，不能直接更新；需核实原卷和身份。'}
        </FeedbackBanner>
      ) : null}
    </section>
  );
}
