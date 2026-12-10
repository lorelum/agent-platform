import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import { authedFetch, readJson, type Schemas } from '../../api/client';
import { EmptyState, ErrorBanner, Icon, Loading } from '../../shared/ui';
import { ResultTime, RunDetail } from './RunResults';
import { runStatus, triggerLabel } from './run-status';

function runsPath(cursor: string | null, runId?: string) {
  const params = new URLSearchParams({ tab: 'runs' });
  if (cursor) params.set('cursor', cursor);
  if (runId) params.set('runId', runId);
  return `?${params}`;
}

export default function RunHistory({ workerId }: { workerId: string }) {
  const [params] = useSearchParams();
  const cursor = params.get('cursor');
  const runId = params.get('runId');
  if (params.get('scope') === 'management') return <p className="muted">运行记录仅在环境所有者的个人视图中可见。</p>;
  return runId ? <div className="run-history-detail stack">
      <Link className="back-link" to={runsPath(cursor)}><Icon name="arrow-left" size={15} />返回运行历史</Link>
      <header className="run-history-heading"><h3>运行结果</h3><span title={runId}>{runId}</span></header>
      <RunDetail key={runId} id={runId} workerId={workerId} />
    </div> : <RunList workerId={workerId} cursor={cursor} />;
}

function RunList({ workerId, cursor }: { workerId: string; cursor: string | null }) {
  const navigate = useNavigate();
  const [lookup, setLookup] = useState('');
  const page = useQuery({
    queryKey: ['agent-runs', workerId, cursor],
    queryFn: async ({ signal }) => {
      const query = new URLSearchParams({ workerId });
      if (cursor) query.set('cursor', cursor);
      return readJson<Schemas['AgentRunPage']>(await authedFetch(`/v1/agent-runs?${query}`, { signal, scope: 'owned' }));
    },
  });
  const next = page.data?.nextCursor;
  return <section className="worker-runs">
    <header className="run-toolbar"><h3>运行记录</h3>
    <form className="run-lookup" onSubmit={event => {
      event.preventDefault();
      if (lookup.trim()) void navigate(runsPath(cursor, lookup.trim().toLowerCase()));
    }}>
      <Icon name="search" size={16} /><label className="sr-only" htmlFor="run-lookup">按 Run ID 查找</label>
      <input className="input" id="run-lookup" type="search" value={lookup} onChange={event => setLookup(event.target.value)}
        placeholder="按 Run ID 查找" required />
      <button className="btn btn-small btn-ghost" type="submit" aria-label="查看结果" disabled={!lookup.trim() || !/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(lookup.trim())}><Icon name="arrow-right" size={15} /></button>
    </form></header>
    <ErrorBanner error={page.error} />
    {page.isPending && <Loading label="正在读取运行历史…" />}
    {page.data?.items.length === 0 && <EmptyState icon="history">暂无运行记录</EmptyState>}
    {!!page.data?.items.length && <div className="table-scroll run-history-scroll"><table className="table run-history-table" aria-label="运行记录">
      <thead><tr><th>Agent 配置 / Run ID</th><th>触发方式</th><th>状态</th><th>受理时间</th><th>派发时间</th></tr></thead>
      <tbody>{page.data.items.map(run => <tr key={run.runId}>
        <td><div className="run-identity"><strong>{run.profileId ?? run.definitionId}</strong><Link to={runsPath(cursor, run.runId)} aria-label={`查看 ${run.profileId ?? run.definitionId} 的运行 ${run.runId}`}>{run.runId}</Link></div></td>
        <td>{triggerLabel(run.source, run.triggerKind)}</td><td><span className="run-status" data-status={run.status}>{runStatus[run.status]}</span></td>
        <td><ResultTime value={run.acceptedAt} /></td>
        <td>{run.dispatchAt ? <ResultTime value={run.dispatchAt} /> : '—'}</td>
      </tr>)}</tbody>
    </table></div>}
    {(cursor || next) && <nav className="run-pager" aria-label="运行历史分页">
      {cursor && <Link className="btn btn-small btn-ghost" to={runsPath(null)}>返回最新记录</Link>}
      {next && <Link className="btn btn-small btn-ghost" to={runsPath(next)}>更早记录<Icon name="arrow-right" size={14} /></Link>}
    </nav>}
  </section>;
}
