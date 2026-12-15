// 激活对话框：把 catalog profile 应用到 running Codex 环境的指定目标。
// 202 只代表受理；operationId 绑定本次提交，回读查不到就如实说没有记录。
import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { isRecord, withNetworkGuard } from '@/api/client';
import { activateProfile } from './api';
import { injectionTargets } from '@/api/containers';
import { providedModels as listUpstreamModels } from '@/features/agent-config/provided-models';
import { StatusBadge, statusLabel } from '@/components/Badge';
import { ErrorBanner } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Field, Loading } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { entriesOf } from './catalog-model';
import { NativeApplyEvidence } from '@/features/agent-config/NativeApplyEvidence';
import { useAssemblyFeedback } from '@/app/AssemblyFeedback';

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

export function ActivateDialog(
  props: {
    profile: CatalogProfile;
    activeAlias: string | null;
  } & (
    | { targetContainer: Schemas['ContainerDetail']; onAccepted: (operationId: string) => void; onCancel: () => void }
    | { targetContainer?: undefined; onAccepted?: never; onCancel: () => void }
  ),
) {
  const { profile, activeAlias, targetContainer, onAccepted, onCancel } = props;
  const embedded = targetContainer !== undefined;
  const [selected, setSelected] = useState(targetContainer?.id ?? '');
  const feedback = useAssemblyFeedback();
  const processing = feedback.pending(selected);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const boundAlias = profile.upstreamAlias ?? null;

  const containersQuery = useQuery({
    ...injectionTargets,
    enabled: targetContainer === undefined,
  });
  const containers = targetContainer ? [targetContainer] : (containersQuery.data ?? []);

  const slugs = profileModelSlugs(profile);
  const modelsQuery = useQuery({
    queryKey: ['provided', 'models', boundAlias ?? '', 'responses', 'activation-check'],
    queryFn: () => withNetworkGuard(() => listUpstreamModels(boundAlias ?? undefined)),
    enabled: slugs !== null,
    retry: false,
  });
  const unmatched =
    slugs !== null && modelsQuery.data
      ? slugs.filter((slug) => !modelsQuery.data.models.some((model) => model.id.trim() === slug))
      : [];
  const checkPending = slugs !== null && modelsQuery.isPending;

  async function onActivate() {
    if (busy || processing || selected === '') return;
    setBusy(true);
    setError(null);
    try {
      const receipt = await withNetworkGuard(() => activateProfile(selected, profile.id));
      feedback.track({
        kind: 'catalog',
        workerId: receipt.containerId,
        workerName: target?.name ?? selected,
        operationId: receipt.operationId,
      });
      if (embedded) onAccepted(receipt.operationId);
      else onCancel();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  const target = containers.find((container) => container.id === selected);
  const canActivate =
    target?.status === 'running' &&
    target.agents?.includes('codex') === true &&
    !checkPending;

  const content = (
    <div className="stack">
      <div className="row small muted">
        {boundAlias !== null ? (
          <>
            <span>上游组</span>
            <span className="chip mono">{boundAlias}</span>
            {boundAlias === activeAlias ? (
              <span className="chip chip-signal">生效中</span>
            ) : activeAlias !== null ? (
              <span>· 非当前生效组</span>
            ) : null}
          </>
        ) : (
          <span>未绑定平台供给</span>
        )}
      </div>

      {!targetContainer ? (
        <FormField label="目标环境">
          {containersQuery.isPending ? <Loading label="读取环境…" /> : null}
          {containersQuery.error ? (
            <div className="row">
              <span className="muted small">读取环境失败。</span>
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
              value={selected}
              onChange={setSelected}
              disabled={busy}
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
                    <span className="row" style={{ gap: 6 }}>
                      <span>{container.name}</span>
                      <span className="mono muted small">{container.id}</span>
                    </span>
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
        </FormField>
      ) : null}

      {containersQuery.data !== undefined &&
      !containers.some(
        (container) =>
          container.status === 'running' &&
          container.agents?.includes('codex') === true &&
          profile.framework === 'codex',
      ) ? (
        <p className="muted small">没有运行中的 Codex 环境。</p>
      ) : null}

      {checkPending ? <p className="muted small">正在校验模型名单…</p> : null}
      {unmatched.length > 0 ? (
        <div className="banner banner-warning" role="status">
          <Icon name="alert" size={16} />
          <div className="banner-body">
            <strong>{unmatched.length} 个模型不在当前名单</strong>
            <div className="mono small">{unmatched.join('、')}</div>
          </div>
        </div>
      ) : null}
      {modelsQuery.error ? (
        <div className="banner banner-warning" role="status">
          <Icon name="alert" size={16} />
          <div className="banner-body">
            <span>模型名单未核实</span>
            <details className="error-details">
              <summary>查看原因</summary>
              <div>{modelsQuery.error instanceof Error ? modelsQuery.error.message : String(modelsQuery.error)}</div>
            </details>
          </div>
        </div>
      ) : null}

      <ErrorBanner error={error} />
      <div className="dialog-actions">
        <button type="button" className="btn" onClick={onCancel} disabled={busy}>
          取消
        </button>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => void onActivate()}
          disabled={busy || processing || !canActivate}
        >
          <Icon name={busy ? 'refresh' : 'download'} size={14} className={busy ? 'spin' : undefined} />
          {busy ? '提交中…' : processing ? '后台处理中' : '应用模型目录'}
        </button>
      </div>
    </div>
  );

  return props.targetContainer !== undefined ? (
    content
  ) : (
    <Dialog title={`应用模型目录 · ${profile.name}`} onDismiss={props.onCancel} dismissDisabled={busy}>
      {content}
    </Dialog>
  );
}

export function ActivationEvidence({
  status,
  loading,
  error,
}: {
  status: CatalogActivationState | undefined;
  loading: boolean;
  error: unknown;
}) {
  const result = status?.result;
  return (
    <div className="env-apply-result stack">
      <div className="card-subtle stack-sm">
        <div className="kv-grid">
          <Field label="当前目录">
            {status?.profileId ? (
              <strong>{status.profileId}</strong>
            ) : (
              <span className="muted">暂无目录</span>
            )}
          </Field>
          <Field label="应用状态">
            {loading ? (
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
          </Field>
        </div>
      </div>
      <ErrorBanner error={status === undefined ? error : null} />
      {status?.failedReason ? <p className="muted small">{status.failedReason}</p> : null}
      {result ? (
        <NativeApplyEvidence result={result} />
      ) : loading ? (
        <Loading label="等待文件、目录与 reload 证据…" />
      ) : null}
    </div>
  );
}
