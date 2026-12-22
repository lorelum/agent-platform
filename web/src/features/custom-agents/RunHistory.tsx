import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import { authedFetch, readJson, type Schemas } from '@/api/client';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading } from '@/components/Layout';
import { ResultTime, RunDetail } from './RunResults';
import { runStatus, triggerLabel } from './run-status';

function runsPath(cursor: string | null, runId?: string) {
  const params = new URLSearchParams({ tab: 'runs' });
  if (cursor) params.set('cursor', cursor);
  if (runId) params.set('runId', runId);
  return `?${params}`;
}

function runStatusTone(status: Schemas['AgentRun']['status']) {
  switch (status) {
    case 'succeeded': return 'badge-ok';
    case 'failed': return 'badge-error';
    case 'unknown': return 'badge-warn';
    case 'accepted':
    case 'dispatching':
    case 'running': return 'badge-info';
    default: return 'badge-neutral';
  }
}

export default function RunHistory({ workerId }: { workerId: string }) {
  const [params] = useSearchParams();
  const cursor = params.get('cursor');
  const runId = params.get('runId');
  if (params.get('scope') === 'management') {
    return <p className="muted">运行记录仅在环境所有者的个人视图中可见。</p>;
  }
  return runId ? (
    <div className="stack">
      <div>
        <Link className="page-back" to={runsPath(cursor)}>
          <Icon name="arrow-left" size={14} />返回运行历史
        </Link>
      </div>
      <section className="card stack">
        <header className="section-head">
          <h3>运行结果</h3>
          <span className="chip mono" title={runId}>{runId}</span>
        </header>
        <RunDetail key={runId} id={runId} workerId={workerId} />
      </section>
    </div>
  ) : (
    <RunList workerId={workerId} cursor={cursor} />
  );
}

const RUN_ID_PATTERN = /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;

function RunList({ workerId, cursor }: { workerId: string; cursor: string | null }) {
  const navigate = useNavigate();
  const [lookup, setLookup] = useState('');
  const trimmedLookup = lookup.trim();
  const validLookup = RUN_ID_PATTERN.test(trimmedLookup);
  const page = useQuery({
    queryKey: ['agent-runs', workerId, cursor],
    queryFn: async ({ signal }) => {
      const query = new URLSearchParams({ workerId });
      if (cursor) query.set('cursor', cursor);
      return readJson<Schemas['AgentRunPage']>(await authedFetch(`/v1/agent-runs?${query}`, { signal, scope: 'owned' }));
    },
  });
  const next = page.data?.nextCursor;

  return (
    <section className="card stack">
      <header className="page-toolbar">
        <h3>运行记录</h3>
        <form
          className="row"
          onSubmit={(event) => {
            event.preventDefault();
            if (validLookup) void navigate(runsPath(cursor, trimmedLookup.toLowerCase()));
          }}
        >
          <label className="search-field" htmlFor="run-lookup">
            <Icon name="search" size={15} />
            <span className="sr-only">按 Run ID 查找</span>
            <input
              id="run-lookup"
              type="search"
              value={lookup}
              onChange={(event) => setLookup(event.target.value)}
              placeholder="按 Run ID 查找"
              required
            />
          </label>
          <button
            className="btn btn-ghost btn-icon-only"
            type="submit"
            aria-label="查看结果"
            disabled={!validLookup}
          >
            <Icon name="arrow-right" size={15} />
          </button>
        </form>
      </header>
      <ErrorBanner error={page.error} />
      {page.isPending ? <Loading label="正在读取运行历史…" /> : null}
      {page.data?.items.length === 0 ? (
        <EmptyState icon="history" compact>
          <h3>暂无后台任务记录</h3>
          <p>这里记录自定义 Agent 的后台运行任务；你在 Paseo Desktop 中的常规对话保存在 Paseo 客户端内。</p>
        </EmptyState>
      ) : null}
      {page.data?.items.length ? (
        <div className="table-wrap">
          <table className="table" aria-label="运行记录">
            <thead>
              <tr>
                <th>Agent 配置 / Run ID</th>
                <th>触发方式</th>
                <th>状态</th>
                <th>受理时间</th>
                <th>派发时间</th>
              </tr>
            </thead>
            <tbody>
              {page.data.items.map((run) => (
                <tr key={run.runId}>
                  <td>
                    <div className="stack-sm" style={{ gap: 2 }}>
                      <strong>{run.profileId ?? run.definitionId}</strong>
                      <Link
                        className="mono small muted"
                        to={runsPath(cursor, run.runId)}
                        aria-label={`查看 ${run.profileId ?? run.definitionId} 的运行 ${run.runId}`}
                      >
                        {run.runId}
                      </Link>
                    </div>
                  </td>
                  <td><span className="chip">{triggerLabel(run.source, run.triggerKind)}</span></td>
                  <td>
                    <span className={`badge ${runStatusTone(run.status)}`} data-status={run.status}>
                      <span className="badge-dot" aria-hidden="true" />
                      {runStatus[run.status]}
                    </span>
                  </td>
                  <td className="muted small"><ResultTime value={run.acceptedAt} /></td>
                  <td className="muted small">{run.dispatchAt ? <ResultTime value={run.dispatchAt} /> : '—'}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      {cursor || next ? (
        <nav className="row" style={{ justifyContent: 'flex-end' }} aria-label="运行历史分页">
          {cursor ? <Link className="btn btn-small btn-ghost" to={runsPath(null)}>返回最新记录</Link> : null}
          {next ? <Link className="btn btn-small btn-ghost" to={runsPath(next)}>更早记录<Icon name="arrow-right" size={14} /></Link> : null}
        </nav>
      ) : null}
    </section>
  );
}
