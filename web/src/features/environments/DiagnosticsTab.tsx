import { useMemo, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { CopyButton } from '@/components/Button';
import { ErrorBanner } from '@/components/Feedback';
import { SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Field, SectionCard } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { getContainerLogs } from './api';
import { RuntimeUpdatePanel } from './RuntimeUpdatePanel';

const TAIL_OPTIONS = [
  { value: '200', label: '最近 200 行' },
  { value: '500', label: '最近 500 行' },
  { value: '2000', label: '最近 2000 行' },
];

export function DiagnosticsTab({
  id,
  detail,
  showFacts = false,
}: {
  id: string;
  detail: Schemas['ContainerDetail'];
  showFacts?: boolean;
}) {
  const [tail, setTail] = useState(200);
  const [auto, setAuto] = useState(false);
  const [filter, setFilter] = useState('');
  const logsQuery = useQuery({
    queryKey: queryKeys.environments.logs(id, tail),
    queryFn: () => withNetworkGuard(() => getContainerLogs(id, tail)),
    retry: false,
    refetchInterval: auto ? 30000 : false,
    refetchIntervalInBackground: false,
  });

  const displayedLogs = useMemo(() => {
    const raw = logsQuery.data ?? '';
    const needle = filter.trim().toLowerCase();
    if (!needle) return raw;
    return raw
      .split('\n')
      .filter((line) => line.toLowerCase().includes(needle))
      .join('\n');
  }, [filter, logsQuery.data]);

  return (
    <>
      <RuntimeUpdatePanel key={id} detail={detail} />

      <SectionCard
        title="运行日志"
        actions={
          <div className="row" style={{ gap: 6 }}>
            {displayedLogs ? <CopyButton value={displayedLogs} label="复制日志" /> : null}
            <button
              type="button"
              className="btn btn-ghost btn-small"
              disabled={logsQuery.isFetching}
              onClick={() => void logsQuery.refetch()}
            >
              <Icon name="refresh" size={14} className={logsQuery.isFetching ? 'spin' : undefined} />
              {logsQuery.isFetching ? '读取中…' : '刷新日志'}
            </button>
          </div>
        }
      >
        <div className="stack">
          <div className="page-toolbar">
            <div className="toolbar-group">
              <SearchInput
                value={filter}
                onChange={setFilter}
                placeholder="筛选关键字"
                ariaLabel="筛选日志关键字"
              />
              <SelectMenu
                ariaLabel="日志行数"
                value={String(tail)}
                onChange={(value) => setTail(Number(value) || 200)}
                options={TAIL_OPTIONS}
              />
              <SelectMenu
                ariaLabel="日志刷新频率"
                value={auto ? '30' : 'manual'}
                onChange={(value) => setAuto(value === '30')}
                options={[
                  { value: 'manual', label: '手动刷新' },
                  { value: '30', label: '每 30 秒刷新' },
                ]}
              />
            </div>
          </div>
          <ErrorBanner error={logsQuery.error} />
          {logsQuery.data !== undefined ? (
            <pre className="log-viewer">
              {displayedLogs === '' ? (filter.trim() ? '（没有匹配的日志行）' : '（空日志）') : displayedLogs}
            </pre>
          ) : logsQuery.isFetching ? (
            <span className="muted small" role="status">
              正在读取日志…
            </span>
          ) : null}
        </div>
      </SectionCard>

      {showFacts ? (
        <SectionCard title="资源事实">
          <ResidentFacts detail={detail} />
        </SectionCard>
      ) : null}
    </>
  );
}

function ResidentFacts({ detail }: { detail: Schemas['ContainerDetail'] }) {
  const [open, setOpen] = useState(false);
  const resident = detail.resident;
  if (!resident) return <p className="muted">尚未采集资源事实。</p>;
  return (
    <details
      className="disclosure"
      data-open={open ? 'true' : 'false'}
      onToggle={(event) => setOpen(event.currentTarget.open)}
    >
      <summary className="disclosure-trigger" style={{ listStyle: 'none' }}>
        <span>查看资源引用与原始记录</span>
        <Icon name="chevron-down" size={14} className="disclosure-chevron" />
      </summary>
      <div className="disclosure-content stack">
        <div className="kv-grid">
          <Field label="事实完整">{resident.complete ? '是' : '否'}</Field>
          <Field label="来源">{resident.source ?? '—'}</Field>
          <Field label="Deployment">
            <span className="mono">{resident.deployment ?? '—'}</span>
          </Field>
          <Field label="Service">
            <span className="mono">{resident.service ?? '—'}</span>
          </Field>
          <Field label="ConfigMap">
            <span className="mono">{resident.configMap ?? '—'}</span>
          </Field>
          <Field label="身份 Secret">
            <span className="mono">{resident.identitySecret ?? '—'}</span>
          </Field>
        </div>
        {resident.legacyFacts ? (
          <p className="muted small">
            原镜像：<span className="mono">{resident.legacyFacts.image}</span>；依据：
            {resident.legacyFacts.evidence}
          </p>
        ) : null}
        <pre className="code-block">
          {JSON.stringify(
            {
              volumeClaims: resident.volumeClaims ?? {},
              secretRefs: resident.secretRefs ?? [],
              pvcs: resident.pvcs ?? [],
            },
            null,
            2,
          )}
        </pre>
      </div>
    </details>
  );
}
