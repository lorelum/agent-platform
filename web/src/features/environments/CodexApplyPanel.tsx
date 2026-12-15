import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { useAssemblyFeedback } from '@/app/AssemblyFeedback';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { SectionCard } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { getCatalogActivationStatus, listProfiles } from '@/features/agent-config/codex/api';
import { ActivateDialog, ActivationEvidence } from '@/features/agent-config/codex/CatalogActivateDialog';
import { providedBindings as gatewayUpstreams } from '@/features/agent-config/provided-models';

export function CodexApplyPanel({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const [profileId, setProfileId] = useState('');
  const [confirming, setConfirming] = useState(false);
  const [operationId, setOperationId] = useState<string>();
  const feedback = useAssemblyFeedback();
  const tracking = feedback.pending(detail.id, 'catalog');
  const profiles = useQuery({
    queryKey: queryKeys.agentConfig.catalogProfiles('codex'),
    queryFn: async () => (await withNetworkGuard(listProfiles)).items.filter((item) => item.framework === 'codex'),
    retry: false,
  });
  const upstreams = useQuery({
    queryKey: queryKeys.agentConfig.providedBindings('responses'),
    queryFn: () => withNetworkGuard(gatewayUpstreams),
    retry: false,
  });
  const status = useQuery({
    queryKey: queryKeys.agentConfig.catalogActivation(detail.id, operationId ?? 'latest'),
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
