import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { authedFetch, readJson, type Schemas } from '../../api/client';
import { ErrorBanner, Loading } from '../../shared/ui';
import { ResultTime, RunDetail } from './RunResults';
import { runSource, runStatus } from './run-status';

const historyPath = '/agent-runs';
const runPath = (id: string) => `${historyPath}/${encodeURIComponent(id)}`;

export default function RunHistory() {
  const { runId } = useParams();
  const [params] = useSearchParams();
  const cursor = params.get('cursor');
  return <div className="page">
    <header className="page-head"><h2>{runId ? '运行结果' : '运行历史'}</h2></header>
    {runId ? <div className="stack">
      <Link className="back-link" to={cursor ? `${historyPath}?${new URLSearchParams({ cursor })}` : historyPath}>返回运行历史</Link>
      <div>Run ID：<code>{runId}</code></div>
      <RunDetail key={runId} id={runId} />
    </div> : <RunList cursor={cursor} />}
  </div>;
}

function RunList({ cursor }: { cursor: string | null }) {
  const navigate = useNavigate();
  const [lookup, setLookup] = useState('');
  const page = useQuery({
    queryKey: ['agent-runs', cursor],
    queryFn: async ({ signal }) => {
      const query = cursor ? `?${new URLSearchParams({ cursor })}` : '';
      return readJson<Schemas['AgentRunPage']>(await authedFetch(`/v1/agent-runs${query}`, { signal, scope: 'owned' }));
    },
  });
  const next = page.data?.nextCursor;
  const search = cursor ? `?${new URLSearchParams({ cursor })}` : '';
  return <div className="stack">
    <form className="row" onSubmit={event => {
      event.preventDefault();
      if (lookup.trim()) void navigate(runPath(lookup.trim().toLowerCase()) + search);
    }}>
      <label htmlFor="run-lookup">按 Run ID 查找</label>
      <input className="input" id="run-lookup" type="search" value={lookup} onChange={event => setLookup(event.target.value)}
        placeholder="输入完整的 Run ID" required />
      <button className="btn" type="submit" disabled={!lookup.trim() || !/^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(lookup.trim())}>查看结果</button>
    </form>
    <ErrorBanner error={page.error} />
    {page.isPending && <Loading label="正在读取运行历史…" />}
    {page.data?.items.length === 0 && <p className="muted">暂无运行记录。</p>}
    {!!page.data?.items.length && <div className="table-scroll"><table className="table" aria-label="运行记录">
      <thead><tr><th>Run ID</th><th>来源</th><th>状态</th><th>Profile / Agent 定义</th><th>Worker</th><th>受理时间</th><th>派发时间</th></tr></thead>
      <tbody>{page.data.items.map(run => <tr key={run.runId}>
        <td><Link to={runPath(run.runId) + search}><code>{run.runId}</code></Link></td>
        <td>{runSource[run.source]}</td><td>{runStatus[run.status]}</td>
        <td><code>{run.profileId ?? run.definitionId}</code></td><td><code>{run.workerId}</code></td>
        <td><ResultTime value={run.acceptedAt} /></td>
        <td>{run.dispatchAt ? <ResultTime value={run.dispatchAt} /> : '—'}</td>
      </tr>)}</tbody>
    </table></div>}
    {(cursor || next) && <nav className="row" aria-label="运行历史分页">
      {cursor && <Link className="btn" to={historyPath}>返回最新记录</Link>}
      {next && <Link className="btn" to={`${historyPath}?${new URLSearchParams({ cursor: next })}`}>更早记录</Link>}
    </nav>}
  </div>;
}
