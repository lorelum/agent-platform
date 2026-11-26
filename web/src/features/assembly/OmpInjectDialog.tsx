// 从 OMP 配置页应用受理时的当前版本；证据与重载结果复用详情页的同一面板。
import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { withNetworkGuard } from '../../api/client';
import type { OmpConfigProfile } from './agentconfig/api';
import { getContainer, listAllContainers } from '../environments/api';
import { Dialog, ErrorBanner, Loading, SelectMenu, StatusBadge, statusLabel } from '../../shared/ui';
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
  const containersQuery = useQuery({
    queryKey: ['containers', 'omp-injection-targets'],
    queryFn: () => withNetworkGuard(listAllContainers),
    retry: false,
  });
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
        <p className="muted">
          应用 <span className="mono">{profile.id}</span> 在受理时的当前版本（此处展示 v{profile.version}），刷新 provider
          目录并 reload 目标会话；实际受理版本以回执为准。失败保留现场，不自动重放。
        </p>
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
          <span className="muted">只有 running 可应用；released 需先唤醒。</span>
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

        <div className="row">
          <button type="button" className="btn btn-ghost" onClick={onCancel} disabled={busy}>
            关闭
          </button>
          {selected !== '' && detailQuery.data ? (
            <span className="muted">目标状态 {statusLabel(detailQuery.data.status)}</span>
          ) : null}
        </div>
      </div>
    </Dialog>
  );
}
