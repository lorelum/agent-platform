import { useEffect, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { ApiError, authedFetch, parseErrorResponse, readJson, type Schemas } from '../../api/client';
import type { operations } from '../../api/types';
import { ErrorBanner, Loading } from '../../shared/ui';

type TriggerPage = operations['listAgentTriggers']['responses'][200]['content']['application/json'];
const active: Record<Schemas['AgentRun']['status'], boolean> = {
  accepted: true, dispatching: true, running: true, succeeded: false, failed: false, unknown: false, cancelled: false,
};
const states = {
  accepted: '已受理', dispatching: '派发中', running: '运行中', succeeded: '已完成',
  failed: '失败', unknown: '结果未知', cancelled: '已取消',
};
const sources = { api: 'API', manual: '人工首发', continuation: '人工续轮', trigger: '自动触发' };
const triggerReasons: Record<string, string> = {
  rule_disabled: '规则已停用', missed_while_offline: '控制面离线，未补发', worker_released: 'Worker 已释放',
  worker_unavailable: 'Worker 不可用', account_disabled: '账号已禁用', definition_unavailable: '定义不可用',
  dispatch_unavailable: '运行派发不可用',
  compaction_requires_history: '压缩上下文需要已有对话历史',
};

export default function AgentRuns() {
  const { runId } = useParams();
  return runId ? <RunDetail key={runId} id={runId} /> : <TriggerHistory />;
}

function TriggerHistory() {
  const navigate = useNavigate();
  const [runID, setRunID] = useState('');
  const [params, setParams] = useSearchParams();
  const ruleID = params.get('ruleId');
  const scheduleID = params.get('scheduleId');
  const selection = ruleID ? `ruleId=${ruleID}` : scheduleID ? `scheduleId=${scheduleID}` : '';
  const cursor = params.get('cursor');
  const rules = useQuery({
    queryKey: ['agent-event-rules'], queryFn: async ({ signal }) =>
      readJson<Schemas['AgentEventRule'][]>(await authedFetch('/v1/agent-event-rules', { signal })),
  });
  const schedules = useQuery({
    queryKey: ['agent-schedules'], queryFn: async ({ signal }) =>
      readJson<Schemas['AgentSchedule'][]>(await authedFetch('/v1/agent-schedules', { signal })),
  });
  const history = useQuery({
    queryKey: ['agent-triggers', selection, cursor], enabled: Boolean(selection),
    queryFn: async ({ signal }) => {
      const query = new URLSearchParams(selection);
      if (cursor) query.set('cursor', cursor);
      return readJson<TriggerPage>(await authedFetch(`/v1/agent-triggers?${query}`, { signal }));
    },
    refetchInterval: cursor ? false : 5000,
  });
  return (
    <div className="page">
      <div className="page-head"><div><h1>运行与交付</h1><p>从事件或定时计划定位 Run，查看文本汇报和下载 Markdown 原件。</p></div></div>
      <form className="card" onSubmit={event => {
        event.preventDefault();
        if (runID.trim()) void navigate(`/agent-runs/${encodeURIComponent(runID.trim())}`);
      }}>
        <label>Run ID <input type="text" value={runID} onChange={event => setRunID(event.target.value)} required /></label>{' '}
        <button className="btn" type="submit">打开运行详情</button>
      </form>
      <section className="card">
        <h2>触发记录</h2>
        <ErrorBanner error={rules.error ?? schedules.error ?? history.error} />
        <label>来源{' '}
          <select value={selection} onChange={event => setParams(new URLSearchParams(event.target.value))}>
            <option value="">选择事件规则或定时计划</option>
            <optgroup label="事件规则">{rules.data?.map(r =>
              <option key={r.id} value={`ruleId=${r.id}`}>{r.source} · {r.eventType} · {r.definitionId} · {r.enabled ? '启用' : '停用'}</option>)}</optgroup>
            <optgroup label="定时计划">{schedules.data?.map(s =>
              <option key={s.id} value={`scheduleId=${s.id}`}>{s.definitionId} · {s.cron} · {s.timezone} · {s.enabled ? '启用' : '停用'}</option>)}</optgroup>
          </select>
        </label>
        {selection && history.isPending ? <Loading /> : null}
        {history.data?.triggers.length === 0 && <p>暂无触发记录。</p>}
        {history.data && history.data.triggers.length > 0 && <ul>
          {history.data.triggers.map(t => <li key={t.id}>
            <strong>{t.scheduledAt ?? t.eventId ?? t.id}</strong>{t.timezone && ` (${t.timezone})`}{' · '}
            {t.runId ? <Link to={`/agent-runs/${t.runId}`}>查看 Run {t.runId}</Link> : (triggerReasons[t.reason ?? ''] ?? t.reason ?? '未派发')}
            {t.missedUntil && `（至 ${t.missedUntil}，不含该时刻）`}
            {' · 记录于 '}{t.recordedAt}
          </li>)}
        </ul>}
        {cursor && <button className="btn" onClick={() => setParams(new URLSearchParams(selection))}>返回最新记录</button>}{' '}
        {history.data?.nextCursor && <button className="btn" onClick={() => {
          const next = new URLSearchParams(selection);
          next.set('cursor', String(history.data.nextCursor));
          setParams(next);
        }}>更早记录</button>}
      </section>
    </div>
  );
}

function RunDetail({ id }: { id: string }) {
  const path = `/v1/agent-runs/${encodeURIComponent(id)}`;
  const run = useQuery({
    queryKey: ['agent-run', id],
    queryFn: async ({ signal }) => readJson<Schemas['AgentRun']>(await authedFetch(path, { signal })),
    refetchInterval: query => query.state.data && active[query.state.data.status] ? 2000 : false,
  });
  const operation = useRef<AbortController | null>(null);
  const [working, setWorking] = useState(false);
  const [feedback, setFeedback] = useState('');
  const [error, setError] = useState<unknown>(null);
  useEffect(() => () => operation.current?.abort(), []);

  async function useOriginal(artifact?: Schemas['AgentRunArtifact']) {
    if (operation.current) return;
    const current = new AbortController();
    operation.current = current;
    setWorking(true);
    setFeedback('');
    setError(null);
    try {
      const endpoint = artifact ? `${path}/artifacts/${encodeURIComponent(artifact.artifactId)}` : `${path}?refreshArtifacts=true`;
      const response = await authedFetch(endpoint, { signal: current.signal });
      if (!response.ok) throw await parseErrorResponse(response);
      if (!artifact) {
        await response.json();
        current.signal.throwIfAborted();
        const refreshed = await run.refetch({ throwOnError: true });
        current.signal.throwIfAborted();
        setFeedback(`已刷新，当前登记原件 ${refreshed.data?.artifacts.length ?? 0} 个。`);
        return;
      }
      const blob = await response.blob();
      current.signal.throwIfAborted();
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = artifact.name;
      link.click();
      setTimeout(() => URL.revokeObjectURL(url), 0);
      setFeedback(`已开始下载 ${artifact.name}。`);
    } catch (cause) {
      if (current.signal.aborted) return;
      if (cause instanceof ApiError && cause.status === 503) setError(new Error('Worker 暂离线。文本和索引仍可查看；请在 Worker 恢复后重试。'));
      else if (cause instanceof ApiError && cause.status === 410) setError(new Error('原件不可用。Worker 可能已删除、原卷已更换，或文件缺失、损坏。'));
      else setError(cause);
    } finally {
      if (operation.current === current) operation.current = null;
      if (!current.signal.aborted) setWorking(false);
    }
  }

  const data = run.data;
  const trigger = data?.trigger;
  const hasDeliveryGap = data && trigger?.requiresReport && !active[data.status] && data.artifacts.length === 0;
  return (
    <div className="page">
      <div className="page-head"><div><Link to="/agent-runs">返回运行与交付</Link><h1>运行详情</h1><p>{id}</p></div></div>
      <ErrorBanner error={run.error} />
      {run.isPending ? <Loading /> : null}
      {data && <>
        <section className="card">
          <h2>{data.definitionId} · {states[data.status]}</h2>
          <p>实际版本：{data.revision === undefined ? '未绑定' : `r${data.revision} · ${data.contentId ?? ''}`}</p>
          <p>Worker：{data.workerId} · 会话：{data.conversationId}</p>
          <p>来源：{sources[data.source]} · {data.mode === 'unattended' ? '无人值守' : '有人值守'}</p>
          {trigger && <p>
            <Link to={`/agent-runs?${trigger.ruleId ? `ruleId=${trigger.ruleId}` : `scheduleId=${trigger.scheduleId}`}`}>触发来源 {trigger.source}</Link>
            {trigger.eventId && ` · 事件 ${trigger.eventId}`}{trigger.scheduledAt && ` · 原定 ${trigger.scheduledAt} (${trigger.timezone})`}
            {' · 受理记录于 '}{trigger.recordedAt}
          </p>}
          {data.failure && <p>运行原因：{data.failure}</p>}
        </section>
        <section className="card">
          <h2>文本汇报</h2>
          {data.report ? <pre style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>{data.report}</pre> : <p>暂无终态文本。</p>}
        </section>
        <section className="card">
          <h2>Markdown 原件</h2>
          <ErrorBanner error={error} />
          <p role="status">{feedback}</p>
          {hasDeliveryGap ? <p><strong>未交付：</strong>本次触发要求 Markdown 原件，但该 Run 还没有登记文件。</p> : data.artifacts.length === 0 ? <p>没有已登记附件。</p> : null}
          {data.artifacts.length > 0 && <ul>{data.artifacts.map(a => <li key={a.artifactId}>
            <button className="btn" disabled={working} onClick={() => void useOriginal(a)}>下载 {a.name}</button>{' '}
            {a.size} 字节 · <code title="SHA-256">{a.sha256}</code>
          </li>)}</ul>}
          <button className="btn" disabled={working || data.revision === undefined} onClick={() => void useOriginal()}>刷新原件索引</button>
        </section>
      </>}
    </div>
  );
}
