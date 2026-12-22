import { useQuery } from '@tanstack/react-query';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Loading } from '@/components/Layout';
import { catalog } from './api';
import { capabilityKinds } from './capability-kinds';

const exceptions: Record<string, string> = { unconfigured: '未配置', unconfirmed: '未确认' };

export function Capabilities({ workerId, title = workerId ? 'Worker 实测能力' : 'Custom 资源' }: { workerId?: string; title?: string }) {
  const result = useQuery(catalog(workerId));
  const records = result.data?.capabilities;
  const observed = workerId ? records?.filter((c) => c.status === 'installed' || c.status === 'configured') : records;
  const unresolved = workerId ? records?.filter((c) => c.status !== 'installed' && c.status !== 'configured') : undefined;

  return (
    <section
      className={workerId ? 'card stack ca-capabilities-card' : 'card card-compact stack ca-capabilities-card'}
      aria-label={title}
    >
      <div className="stack-sm" style={{ gap: 4 }}>
        <header className="section-head">
          <h3>{title}</h3>
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-small"
            aria-label={`刷新 ${title}`}
            title="刷新"
            disabled={result.isFetching}
            onClick={() => void result.refetch()}
          >
            <Icon name="refresh" size={14} className={result.isFetching ? 'spin' : undefined} />
          </button>
        </header>
        {!workerId ? (
          <p className="muted small" style={{ margin: 0 }}>
            配置自定义 Agent 时可选用的内置工具、技能与 MCP 能力清单。
          </p>
        ) : null}
      </div>
      <ErrorBanner error={result.error} />
      {result.isPending ? (
        <Loading />
      ) : records ? (
        <div className="stack ca-capabilities-body">
          {observed?.length ? (
            <div className="stack" {...(!workerId && { role: 'region', 'aria-label': 'Custom 资源列表', tabIndex: 0 })}>
              {capabilityKinds.map(({ kind, label, icon }) => {
                const items = observed.filter((c) => c.kind === kind);
                if (!items.length) return null;
                return (
                  <section className="stack-sm" key={kind} aria-label={label}>
                    <h4 className="row small" style={{ fontWeight: 'var(--weight-semibold)', color: 'var(--ink-secondary)' }}>
                      <Icon name={icon} size={15} weight="duotone" />
                      {label}
                    </h4>
                    <ul className="cap-chip-grid" style={{ listStyle: 'none', padding: 0 }}>
                      {items.map((c) => (
                        <li key={`${c.sourceId ?? ''}:${c.name}`}>
                          <span className="chip">
                            <span>{c.name}</span>
                            {c.policy === 'ask' ? <span className="muted">ask</span> : null}
                            {c.version && (c.status === 'declared' || c.status === 'installed' || c.status === 'configured') ? (
                              <span className="muted mono" title={c.version}>
                                {kind === 'mcp' ? `协议 ${c.version}` : c.version.startsWith(`${c.name}/`) ? c.version.slice(c.name.length + 1) : c.version}
                              </span>
                            ) : null}
                          </span>
                        </li>
                      ))}
                    </ul>
                  </section>
                );
              })}
            </div>
          ) : null}
          {!records.length ? (
            <p className="muted small">{workerId ? '尚无已确认的能力' : '暂无 Custom 资源'}</p>
          ) : null}
          {unresolved?.length ? (
            <details className="card-subtle" open={!observed?.length}>
              <summary className="small" style={{ fontWeight: 'var(--weight-medium)' }}>
                未确认或未配置（{unresolved.length}）
              </summary>
              <ul className="stack-sm" style={{ listStyle: 'none', padding: 0, marginTop: 'var(--space-2)' }}>
                {unresolved.map((c) => (
                  <li className="row small" key={`${c.kind}:${c.sourceId ?? ''}:${c.name}`}>
                    <span className="mono">{c.name}</span>
                    <span className="chip">{exceptions[c.status] ?? '未确认'}</span>
                    {c.reason ? <small className="muted">{c.reason}</small> : null}
                  </li>
                ))}
              </ul>
            </details>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}
