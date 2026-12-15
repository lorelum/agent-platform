import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Field, SectionCard } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { getContainerLogs } from './api';

export function DiagnosticsTab({ id, detail }: { id: string; detail: Schemas['ContainerDetail'] }) {
  const [tailInput, setTailInput] = useState('20');
  const [tail, setTail] = useState<number | null>(null);
  const [auto, setAuto] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const logsQuery = useQuery({
    queryKey: queryKeys.environments.logs(id, tail),
    queryFn: () => withNetworkGuard(() => getContainerLogs(id, tail ?? 20)),
    enabled: tail !== null,
    retry: false,
    refetchInterval: auto && tail !== null ? 30000 : false,
    refetchIntervalInBackground: false,
  });

  function loadLogs() {
    const value = Number(tailInput);
    if (!Number.isInteger(value) || value < 1 || value > 10000) {
      setFormError('tail 必须是 1–10000 的整数。');
      return false;
    }
    setFormError(null);
    if (value === tail) void logsQuery.refetch();
    else setTail(value);
    return true;
  }

  return (
    <>
      <SectionCard title="日志">
        <div className="stack">
          <form
            className="row"
            onSubmit={(event) => {
              event.preventDefault();
              loadLogs();
            }}
          >
            <label className="row">
              <span className="muted small">最近行数</span>
              <input
                type="number"
                className="input"
                style={{ width: 92 }}
                min={1}
                max={10000}
                value={tailInput}
                onChange={(event) => setTailInput(event.target.value)}
                aria-label="日志行数"
              />
            </label>
            <button type="submit" className="btn" disabled={logsQuery.isFetching}>
              <Icon name="refresh" size={14} className={logsQuery.isFetching ? 'spin' : undefined} />
              {logsQuery.isFetching ? '读取中…' : tail === null ? '读取日志' : '刷新日志'}
            </button>
            <SelectMenu
              ariaLabel="日志刷新频率"
              value={auto ? '30' : 'manual'}
              onChange={(value) => {
                if (value === '30' && tail === null && !loadLogs()) return;
                setAuto(value === '30');
              }}
              options={[
                { value: 'manual', label: '手动刷新' },
                { value: '30', label: '每 30 秒刷新' },
              ]}
            />
            {formError !== null ? <span className="form-error">{formError}</span> : null}
          </form>
          <ErrorBanner error={logsQuery.error} />
          {logsQuery.data !== undefined ? (
            <pre className="log-viewer">{logsQuery.data === '' ? '（空日志）' : logsQuery.data}</pre>
          ) : logsQuery.isFetching ? (
            <span className="muted small" role="status">
              正在读取日志…
            </span>
          ) : null}
        </div>
      </SectionCard>

      <SectionCard title="资源事实">
        <ResidentFacts detail={detail} />
      </SectionCard>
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
