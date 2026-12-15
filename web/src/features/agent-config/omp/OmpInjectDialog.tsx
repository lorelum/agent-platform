// 从 OMP 配置页应用受理时的当前版本；证据与重载结果复用详情页的同一面板。
import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { withNetworkGuard } from '@/api/client';
import type { OmpConfigProfile } from './api';
import { getContainer, injectionTargets } from '@/api/containers';
import { StatusBadge } from '@/components/Badge';
import { ErrorBanner } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Loading } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { OmpApplyPanel } from './OmpApplyPanel';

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
    <Dialog title={`应用 OMP 配置 · ${profile.name}`} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <p className="muted small">
          <span className="mono">{profile.id} · v{profile.version}</span>（实际应用版本以受理时为准）
        </p>
        <FormField label="目标环境">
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
                  <span className="row" style={{ gap: 6 }}>
                    <span>{container.name}</span>
                    <span className="mono muted small">{container.id}</span>
                  </span>
                ),
                note: <StatusBadge value={container.status} />,
              }))}
            />
          ) : null}
        </FormField>

        {selected !== '' ? (
          detailQuery.isPending ? (
            <Loading label="读取环境详情…" />
          ) : detailQuery.data ? (
            <OmpApplyPanel
              key={selected}
              detail={detailQuery.data}
              lockedConfigId={profile.id}
              onAccepted={onCancel}
              onCancel={onCancel}
              onBusyChange={setBusy}
            />
          ) : (
            <>
              <ErrorBanner error={detailQuery.error} />
              <div className="dialog-actions">
                <button type="button" className="btn" onClick={onCancel} disabled={busy}>
                  关闭
                </button>
              </div>
            </>
          )
        ) : (
          <div className="dialog-actions">
            <button type="button" className="btn" onClick={onCancel} disabled={busy}>
              取消
            </button>
          </div>
        )}
      </div>
    </Dialog>
  );
}
