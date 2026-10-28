// 激活对话框：把 catalog profile 应用到 running Codex 环境的指定目标。
// 202 只代表受理；operationId 绑定本次提交，回读查不到就如实说没有记录。
import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { isRecord, withNetworkGuard } from '../api/client';
import {
  activateProfile,
  getCatalogActivationStatus,
  listAllContainers,
  listUpstreamModels,
} from '../api/endpoints';
import { Dialog, ErrorBanner, Icon, InfoBanner, Loading, SelectMenu, StatusBadge, statusLabel } from '../ui';
import { entriesOf } from '../catalog';
import './environments.css';

type CatalogProfile = Schemas['CatalogProfile'];
type CatalogActivationState = Schemas['CatalogActivationStatus'];

/** profile 的请求模型（data.entries[].model）；无条目时不做校验。 */
function profileModelSlugs(profile: CatalogProfile): string[] | null {
  const entries = entriesOf(profile.data);
  if (entries === null) return null;
  const slugs = entries
    .map((entry) => (isRecord(entry) && typeof entry.model === 'string' ? entry.model.trim() : ''))
    .filter((slug) => slug !== '');
  return slugs.length > 0 ? slugs : null;
}

export function ActivateDialog(props: {
  profile: CatalogProfile;
  upstream: string | null;
  upstreamFailed: boolean;
  activeAlias: string | null;
} & (
  | { targetContainer: Schemas['ContainerDetail']; onAccepted: (operationId: string) => void; onCancel?: never }
  | { targetContainer?: undefined; onAccepted?: never; onCancel: () => void }
)) {
  const { profile, upstream, upstreamFailed, activeAlias, targetContainer, onAccepted, onCancel } = props;
  const embedded = targetContainer !== undefined;
  const queryClient = useQueryClient();
  const [selected, setSelected] = useState(targetContainer?.id ?? '');
  const [accepted, setAccepted] = useState<{ containerId: string; operationId: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [interruptAccepted, setInterruptAccepted] = useState(false);
  const [riskAccepted, setRiskAccepted] = useState(false);
  const boundAlias = profile.upstreamAlias ?? null;

  const containersQuery = useQuery({
    queryKey: ['containers', 'activation-targets'],
    queryFn: () => withNetworkGuard(listAllContainers),
    retry: false,
    enabled: targetContainer === undefined,
  });
  const containers = targetContainer ? [targetContainer] : containersQuery.data ?? [];

  const slugs = profileModelSlugs(profile);
  const modelsQuery = useQuery({
    queryKey: ['gateway', 'upstream-models', boundAlias ?? '', 'responses', 'activation-check'],
    queryFn: () => withNetworkGuard(() => listUpstreamModels(boundAlias ?? undefined)),
    enabled: slugs !== null,
    retry: false,
  });
  const unmatched =
    slugs !== null && modelsQuery.data
      ? slugs.filter((slug) => !modelsQuery.data.models.some((model) => model.id.trim() === slug))
      : [];
  const checkPending = slugs !== null && modelsQuery.isPending;

  const statusQuery = useQuery({
    queryKey: ['catalog-activation', accepted?.containerId ?? '', accepted?.operationId ?? ''],
    queryFn: () =>
      withNetworkGuard(() => getCatalogActivationStatus(accepted?.containerId ?? '', accepted?.operationId)),
    enabled: accepted !== null && !embedded,
    retry: false,
    refetchInterval: (query) => (query.state.data?.status === 'activating' ? 2000 : false),
    refetchIntervalInBackground: false,
  });
  const status: CatalogActivationState | undefined = statusQuery.data;

  async function onActivate() {
    if (busy || selected === '') return;
    setBusy(true);
    setError(null);
    try {
      const receipt = await withNetworkGuard(() => activateProfile(selected, profile.id));
      setAccepted({ containerId: receipt.containerId, operationId: receipt.operationId });
      onAccepted?.(receipt.operationId);
      setInterruptAccepted(false);
      void queryClient.invalidateQueries({ queryKey: ['containers', 'activation-targets'] });
      void queryClient.invalidateQueries({ queryKey: ['environments'] });
      void queryClient.invalidateQueries({ queryKey: ['environment', selected] });
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  const target = containers.find((container) => container.id === selected);
  const canActivate =
    target?.status === 'running' && target.agents?.includes('codex') === true &&
    interruptAccepted && !checkPending && !(unmatched.length > 0 && !riskAccepted);

  const content = (
    <>
      {accepted !== null && !embedded ? (
        <div className="stack">
          <InfoBanner title={status?.status === 'activating' ? '已受理，等待逐项结果' : '激活已受理'}>
            <div>
              目标环境 <span className="mono">{accepted.containerId}</span>
              {accepted.operationId ? (
                <>
                  {' '}
                  · 操作 <span className="mono">{accepted.operationId}</span>
                </>
              ) : null}
            </div>
          </InfoBanner>
          <ActivationEvidence
            status={status}
            loading={statusQuery.isPending}
            error={statusQuery.error}
            onRefresh={() => void statusQuery.refetch()}
          />
          <div className="row">
            <button type="button" className="btn btn-ghost" onClick={onCancel}>
              关闭
            </button>
          </div>
        </div>
      ) : (
        <div className="stack">
          <p className="muted">
            {boundAlias !== null ? (
              <>
                上游组 <span className="mono">{boundAlias}</span>
                {boundAlias === activeAlias ? (
                  <span className="env-agent">生效中</span>
                ) : activeAlias !== null ? (
                  <span> · 非当前生效组</span>
                ) : null}
              </>
            ) : (
              <>
                当前上游：
                {upstream !== null ? (
                  <span className="mono">{upstream}</span>
                ) : upstreamFailed ? (
                  '读取失败'
                ) : (
                  '读取中…'
                )}
              </>
            )}
          </p>

          {!targetContainer ? (
          <div className="form-field">
            <span>目标环境</span>
            {containersQuery.isPending ? <Loading label="读取环境…" /> : null}
            {containersQuery.error ? (
              <div className="row">
                <span className="muted">读取环境失败。</span>
                <button
                  type="button"
                  className="btn btn-small"
                  onClick={() => void containersQuery.refetch()}
                >
                  重试
                </button>
              </div>
            ) : null}
            {containersQuery.data ? (
              <SelectMenu
                ariaLabel="选择目标环境"
                className="activate-container-select"
                value={selected}
                onChange={setSelected}
                placeholder="选择运行中的 Codex 环境"
                searchable
                searchPlaceholder="搜索名称或 ID"
                emptyText="没有匹配的环境"
                options={containers.map((container) => {
                  const running = container.status === 'running';
                  const frameworkMatch =
                    container.agents?.includes('codex') === true && profile.framework === 'codex';
                  return {
                    value: container.id,
                    disabled: !running || !frameworkMatch,
                    triggerLabel: `${container.name}（${container.id}）`,
                    searchText: `${container.name} ${container.id} ${container.status}`,
                    label: (
                      <>
                        <span className="select-option-main">{container.name}</span>
                        <span className="select-option-sub mono">{container.id}</span>
                      </>
                    ),
                    note: !running
                      ? statusLabel(container.status)
                      : !frameworkMatch
                        ? '未安装 Codex'
                        : statusLabel(container.status),
                  };
                })}
              />
            ) : null}
          </div>
          ) : null}

          {containersQuery.data !== undefined &&
          !containers.some(
            (container) =>
              container.status === 'running' &&
              container.agents?.includes('codex') === true &&
              profile.framework === 'codex',
          ) ? (
            <p className="muted">没有运行中的 Codex 环境。</p>
          ) : null}

          {checkPending ? <p className="muted">正在校验模型名单…</p> : null}
          {unmatched.length > 0 ? (
            <div className="banner banner-warn" role="alert">
              <div className="banner-title">
                <Icon name="alert" size={15} /> {unmatched.length} 个模型不在当前名单
              </div>
              <div className="mono">{unmatched.join('、')}</div>
              <div className="banner-meta">名单为精确匹配；确认后仍可继续。</div>
              <label className="confirm-check">
                <input
                  type="checkbox"
                  checked={riskAccepted}
                  onChange={(event) => setRiskAccepted(event.target.checked)}
                />
                知悉风险，仍然激活
              </label>
            </div>
          ) : null}
          {modelsQuery.error ? (
            <p className="muted">
              无法校验模型名单（
              {modelsQuery.error instanceof Error ? modelsQuery.error.message : String(modelsQuery.error)}
              ）；已跳过。
            </p>
          ) : null}

          <label className="confirm-check">
            <input
              type="checkbox"
              checked={interruptAccepted}
              onChange={(event) => setInterruptAccepted(event.target.checked)}
            />
            应用会中断目标会话的当前操作，不会自动续跑。
          </label>
          <ErrorBanner error={error} />
          <div className="row">
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void onActivate()}
              disabled={busy || !canActivate}
            >
              <Icon name={busy ? 'refresh' : 'download'} size={14} className={busy ? 'spin' : undefined} />
              {busy ? '提交中…' : '应用并重载'}
            </button>
            {!embedded ? (
              <button type="button" className="btn btn-ghost" onClick={onCancel} disabled={busy}>取消</button>
            ) : null}
          </div>
        </div>
      )}
    </>
  );
  return props.targetContainer !== undefined ? content : (
    <Dialog title={`应用模型目录 · ${profile.name}`} onDismiss={props.onCancel} dismissDisabled={busy} wide>
      {content}
    </Dialog>
  );
}

export function ActivationEvidence({
  status,
  loading,
  error,
  onRefresh,
}: {
  status: CatalogActivationState | undefined;
  loading: boolean;
  error: unknown;
  onRefresh?: () => void;
}) {
  const result = status?.result;
  return (
    <div className="env-apply-result">
      <div className="row">
        <span className="muted">状态</span>
        {loading ? (
          <span className="muted">读取中…</span>
        ) : status ? (
          <StatusBadge value={status.status} />
        ) : (
          <span className="muted">—</span>
        )}
        {onRefresh ? (
          <button type="button" className="btn btn-ghost btn-small" onClick={onRefresh}>刷新</button>
        ) : null}
      </div>
      <ErrorBanner error={status === undefined ? error : null} />
      {status?.failedReason ? <p className="env-warning-line">{status.failedReason}</p> : null}
      {result ? (
        <>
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
            <summary>逐目录与逐会话结果</summary>
            <div className="env-disclosure-body">
              {result.directories.length === 0 ? (
                <p className="muted">没有已确认的目录。</p>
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
                  {result.discovery.status === 'succeeded' ? '没有匹配的顶层会话。' : '未确认目标会话集合。'}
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
        </>
      ) : loading ? (
        <Loading label="等待文件、目录与 reload 证据…" />
      ) : (
        <p className="muted">没有逐项证据；不能据此推断已生效。</p>
      )}
    </div>
  );
}
