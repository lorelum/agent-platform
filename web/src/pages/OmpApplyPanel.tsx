import { useEffect, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import type { OmpApplyStatus } from '../api/endpoints';
import { applyContainerOmpConfig, getContainerOmpConfigStatus, listOmpConfigs } from '../api/endpoints';
import { ErrorBanner, Field, Icon, InfoBanner, Loading, SelectMenu, StatusBadge, statusLabel } from '../ui';
import './environments.css';

/**
 * OMP 配置应用与逐阶段证据。详情页与「注入容器」弹窗共用：
 * - 受理返回 operationId；回读带同一 operationId，查不到就如实说没有记录，
 *   不把“最近一次”冒充本次提交；
 * - 只读轮询在 applying 期间进行，后台标签页不轮询；
 * - 写操作不做自动重试。
 */
export function OmpApplyPanel({
  detail,
  lockedConfigId,
}: {
  detail: Schemas['ContainerDetail'];
  /** 从 OMP 配置页进入时固定配置；详情页不传，允许保持当前快照。 */
  lockedConfigId?: string;
}) {
  const queryClient = useQueryClient();
  const [configId, setConfigId] = useState(lockedConfigId ?? '');
  const [operationId, setOperationId] = useState<string>();
  const [confirmed, setConfirmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const configsQuery = useQuery({
    queryKey: ['omp', 'configs'],
    queryFn: async () => (await withNetworkGuard(listOmpConfigs)).items,
    enabled: lockedConfigId === undefined,
    retry: false,
  });

  const statusQuery = useQuery({
    queryKey: ['omp-apply', detail.id, operationId ?? 'latest'],
    queryFn: () => withNetworkGuard(() => getContainerOmpConfigStatus(detail.id, operationId)),
    retry: false,
    refetchInterval: (query) => (query.state.data?.status === 'applying' ? 2000 : false),
    refetchIntervalInBackground: false,
  });

  const status: OmpApplyStatus | undefined = statusQuery.data;
  const ompInstalled = detail.omp !== undefined || detail.resident?.combination?.agents.omp !== undefined;
  const hasSnapshot = detail.omp !== undefined || configId !== '';
  const canApply = detail.status === 'running' && ompInstalled && hasSnapshot;

  // 终态回读后刷新详情里的已应用快照；只刷新读取，不重试写操作。
  useEffect(() => {
    if (status === undefined) return;
    if (!['activated', 'partial', 'failed'].includes(status.status)) return;
    void queryClient.invalidateQueries({ queryKey: ['environment', detail.id] });
  }, [detail.id, queryClient, status?.status]);

  async function onApply() {
    if (busy) return;
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      const receipt = await withNetworkGuard(() =>
        applyContainerOmpConfig(detail.id, lockedConfigId ?? (configId === '' ? undefined : configId)),
      );
      setOperationId(receipt.operationId);
      setConfirmed(false);
      setNotice(`${receipt.ompConfigId} · v${receipt.version}`);
      void queryClient.invalidateQueries({ queryKey: ['environment', detail.id] });
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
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
          disabled={statusQuery.isFetching}
        >
          <Icon name="refresh" size={14} className={statusQuery.isFetching ? 'spin' : undefined} /> 刷新状态
        </button>
      </div>

      <ErrorBanner error={error ?? statusQuery.error} />
      {notice !== null ? <InfoBanner title="应用已受理">{notice}</InfoBanner> : null}

      {detail.omp !== undefined ? (
        <div className="field-grid">
          <Field label="已应用配置">
            <span className="mono">{detail.omp.configId}</span>
          </Field>
          <Field label="快照版本">{detail.omp.version}</Field>
          <Field label="应用时间">{new Date(detail.omp.appliedAt).toLocaleString()}</Field>
        </div>
      ) : (
        <p className="muted">该环境还没有已应用的 OMP 快照。</p>
      )}

      <div className="env-apply-result">
        <div className="env-stage-grid">
          <div className="env-stage">
            <span className="muted">状态</span>
            {statusQuery.isPending ? (
              <span className="muted">读取中…</span>
            ) : status ? (
              <StatusBadge value={status.status} />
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
        {statusQuery.error !== null && statusQuery.error !== undefined ? (
          <p className="env-warning-line">该操作暂时没有可读取的状态记录；不能据此推断成功或失败。</p>
        ) : null}
        {status?.failedReason ? <p className="env-warning-line">{status.failedReason}</p> : null}
        {status?.result ? (
          <OmpEvidence result={status.result} />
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
        <p className="env-warning-line">未安装 OMP。先在「维护」的整组更新中加装；这里不会安装程序。</p>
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
            应用会中断目标会话的当前操作，不会自动续跑。
          </label>
          <div className="row">
            <button
              type="button"
              className="btn"
              onClick={() => void onApply()}
              disabled={busy || !confirmed}
            >
              <Icon name={busy ? 'refresh' : 'power'} size={14} className={busy ? 'spin' : undefined} />
              {busy ? '提交中…' : '应用并重载'}
            </button>
          </div>
        </>
      ) : null}
    </section>
  );
}

function OmpEvidence({ result }: { result: NonNullable<OmpApplyStatus['result']> }) {
  return (
    <div className="env-apply-result">
      <div className="env-stage-grid">
        <div className="env-stage">
          <span className="muted">文件</span>
          <StatusBadge value={result.file.status} />
          {result.file.reason ? <span className="muted">{result.file.reason}</span> : null}
        </div>
        <div className="env-stage">
          <span className="muted">目录发现</span>
          <StatusBadge value={result.discovery.status} />
          {result.discovery.reason ? <span className="muted">{result.discovery.reason}</span> : null}
        </div>
      </div>
      <details className="env-disclosure">
        <summary>逐目录与逐会话证据</summary>
        <div className="env-disclosure-body">
          {result.directories.length === 0 ? (
            <p className="muted">没有已确认的目录刷新。</p>
          ) : (
            <div className="table-scroll">
              <table className="table">
                <thead>
                  <tr>
                    <th>cwd</th>
                    <th>状态</th>
                    <th>原因</th>
                  </tr>
                </thead>
                <tbody>
                  {result.directories.map((item, index) => (
                    <tr key={`${item.cwd}-${index}`}>
                      <td className="mono">{item.cwd}</td>
                      <td>{statusLabel(item.status)}</td>
                      <td>{item.reason ?? '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          {result.sessions.length === 0 ? (
            <p className="muted">
              {result.discovery.status === 'succeeded' ? '没有匹配的目标会话。' : '尚未确认目标会话范围。'}
            </p>
          ) : (
            <div className="table-scroll">
              <table className="table">
                <thead>
                  <tr>
                    <th>agentId</th>
                    <th>cwd</th>
                    <th>状态</th>
                    <th>原因</th>
                  </tr>
                </thead>
                <tbody>
                  {result.sessions.map((item, index) => (
                    <tr key={`${item.agentId}-${index}`}>
                      <td className="mono">{item.agentId}</td>
                      <td className="mono">{item.cwd}</td>
                      <td>{statusLabel(item.status)}</td>
                      <td>{item.reason ?? '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </details>
    </div>
  );
}
