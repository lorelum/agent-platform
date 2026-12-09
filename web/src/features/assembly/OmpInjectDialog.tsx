// 从 OMP 配置页应用受理时的当前版本；证据与重载结果复用详情页的同一面板。
import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { withNetworkGuard } from '../../api/client';
import type { OmpConfigProfile } from './agentconfig/api';
import { getContainer } from '../environments/api';
import { injectionTargets } from './injection-targets';
import { Dialog, ErrorBanner, Loading, SelectMenu, StatusBadge } from '../../shared/ui';
import { OmpApplyPanel } from './OmpApplyPanel';
import '../environments/environments.css';

export default function OmpInjectDialog({
  profile,
  onCancel,
}: {
  profile: OmpConfigProfile;
  onCancel: () => void;
}) {
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const containersQuery = useQuery(injectionTargets);
  const detailQuery = useQuery({
    queryKey: ['environment', selected],
    queryFn: () => withNetworkGuard(() => getContainer(selected)),
    enabled: selected !== '',
    retry: false,
  });
  const containers = containersQuery.data ?? [];

  return (
    <Dialog title={`应用 OMP 配置 · ${profile.name}`} onDismiss={onCancel} dismissDisabled={busy} wide>
      <div className="stack">
        <p className="resource-meta">{profile.id} · v{profile.version}（实际应用版本以受理时为准）</p>
        <div className="form-field">
          <span>目标环境</span>
          {containersQuery.isPending ? <Loading label="读取环境…" /> : null}
          <ErrorBanner error={containersQuery.error} />
          {containersQuery.data ? (
            <SelectMenu
              ariaLabel="选择目标环境"
              value={selected}
              onChange={setSelected}
              disabled={busy}
              placeholder="选择环境"
              searchable
              searchPlaceholder="搜索名称或 ID"
              options={containers.map((container) => ({
                value: container.id,
                triggerLabel: `${container.name}（${container.id}）`,
                searchText: `${container.name} ${container.id} ${container.status}`,
                label: (
                  <>
                    <span className="select-option-main">{container.name}</span>
                    <span className="select-option-sub mono">{container.id}</span>
                  </>
                ),
                note: <StatusBadge value={container.status} />,
              }))}
            />
          ) : null}
        </div>

        {selected !== '' ? (
          detailQuery.isPending ? (
            <Loading label="读取环境详情…" />
          ) : detailQuery.data ? (
            <OmpApplyPanel key={selected} detail={detailQuery.data} lockedConfigId={profile.id} onAccepted={onCancel} onBusyChange={setBusy} />
          ) : (
            <ErrorBanner error={detailQuery.error} />
          )
        ) : null}

      </div>
    </Dialog>
  );
}
