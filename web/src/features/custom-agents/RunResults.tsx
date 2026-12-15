import { useEffect, useRef, useState } from 'react';
import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError, authedFetch, parseErrorResponse, readJson, type Schemas } from '@/api/client';
import type { operations } from '@/api/types';
import { ErrorBanner, FeedbackBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Loading } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { activeRun, runStatus, triggerLabel, triggerReason } from './run-status';

type TriggerPage = operations['listAgentTriggers']['responses'][200]['content']['application/json'];
type Trigger = Schemas['AgentTrigger'];
type Run = Schemas['AgentRun'];

function missingOriginal(trigger: Trigger, run: Run) {
  return trigger.requiresReport && !activeRun[run.status] && !run.artifacts.length;
}

const timeOptions: Intl.DateTimeFormatOptions = { year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' };
const localTime = new Intl.DateTimeFormat('zh-CN', timeOptions);

export function ResultTime({ value, timezone }: { value: string; timezone?: string }) {
  const parsed = value ? new Date(value) : null;
  if (!parsed || Number.isNaN(parsed.getTime())) return <span className="muted">—</span>;
  const formatter = timezone ? new Intl.DateTimeFormat('zh-CN', { ...timeOptions, timeZone: timezone }) : localTime;
  const text = formatter.format(parsed);
  return <time dateTime={value} title={timezone}>{text}</time>;
}

export function ReceiptOutcome({ trigger, run }: { trigger: Trigger; run?: Run }) {
  const outcome = trigger.status === 'not_dispatched'
    ? `未派发：${triggerReason(trigger.reason)}`
    : !run
      ? '已受理'
      : runStatus[run.status] + (missingOriginal(trigger, run) ? ' · 缺少原件' : '');
  return (
    <div className="row small">
      <span className="muted">
        <ResultTime value={trigger.scheduledAt ?? trigger.recordedAt} timezone={trigger.timezone} />
        {trigger.missedUntil ? <> 至 <ResultTime value={trigger.missedUntil} timezone={trigger.timezone} /> 前</> : null}
      </span>
      <span className="chip">{outcome}</span>
    </div>
  );
}

export function useRun(id: string | undefined) {
  return useQuery({
    queryKey: ['agent-run', id],
    queryFn: id ? async ({ signal }) => readJson<Schemas['AgentRun']>(await authedFetch(`/v1/agent-runs/${encodeURIComponent(id)}`, { signal, scope: 'owned' })) : skipToken,
    refetchInterval: (q) => q.state.data && activeRun[q.state.data.status] ? 2000 : false,
  });
}

export function useTriggerHistory(source: string, cursor: number | null, live = false) {
  return useQuery({
    queryKey: ['agent-triggers', source, cursor],
    queryFn: async ({ signal }) => {
      const query = new URLSearchParams(source);
      if (cursor !== null) query.set('cursor', String(cursor));
      return readJson<TriggerPage>(await authedFetch(`/v1/agent-triggers?${query}`, { signal, scope: 'owned' }));
    },
    refetchInterval: live ? 5000 : false,
  });
}

export function RunResultsDialog({ source, initialReceipt, onClose }: { source: string; initialReceipt?: Trigger; onClose: () => void }) {
  const [receipt, setReceipt] = useState(initialReceipt);
  const [cursor, setCursor] = useState<number | null>(null);
  return (
    <Dialog title={receipt?.runId ? '运行结果' : '触发记录'} wide onDismiss={onClose}>
      {receipt?.runId ? (
        <div className="stack">
          {!initialReceipt ? (
            <div>
              <button type="button" className="btn btn-ghost btn-small" onClick={() => setReceipt(undefined)}>
                <Icon name="arrow-left" size={14} />返回触发记录
              </button>
            </div>
          ) : null}
          <RunDetail key={receipt.runId} id={receipt.runId} receipt={receipt} />
        </div>
      ) : (
        <TriggerHistory source={source} cursor={cursor} setCursor={setCursor} openRun={setReceipt} />
      )}
    </Dialog>
  );
}

function TriggerHistory({ source, cursor, setCursor, openRun }: {
  source: string; cursor: number | null; setCursor: (cursor: number | null) => void; openRun: (receipt: Trigger) => void;
}) {
  const history = useTriggerHistory(source, cursor);
  const client = useQueryClient();
  const next = history.data?.nextCursor;
  return (
    <div className="stack">
      <ErrorBanner error={history.error} />
      {history.isPending ? <Loading /> : null}
      {history.data?.triggers.length === 0 ? <p className="muted small">暂无触发记录。</p> : null}
      {history.data && history.data.triggers.length > 0 ? (
        <ul className="resource-list">
          {history.data.triggers.map((trigger) => (
            <li className="resource-row" key={trigger.id}>
              <ReceiptOutcome trigger={trigger} run={trigger.runId ? client.getQueryData<Run>(['agent-run', trigger.runId]) : undefined} />
              {trigger.runId ? (
                <button type="button" className="btn btn-ghost btn-small" onClick={() => openRun(trigger)}>
                  查看结果
                </button>
              ) : null}
            </li>
          ))}
        </ul>
      ) : null}
      {cursor !== null || next != null ? (
        <div className="row" style={{ justifyContent: 'flex-end' }}>
          {cursor !== null ? <button type="button" className="btn btn-small" onClick={() => setCursor(null)}>返回最新记录</button> : null}
          {next != null ? <button type="button" className="btn btn-small" onClick={() => setCursor(next)}>更早记录</button> : null}
        </div>
      ) : null}
    </div>
  );
}

export function RunDetail({ id, receipt, workerId }: { id: string; receipt?: Trigger; workerId?: string }) {
  const path = `/v1/agent-runs/${encodeURIComponent(id)}`;
  const run = useRun(id);
  const client = useQueryClient();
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
      const response = await authedFetch(endpoint, { signal: current.signal, scope: 'owned' });
      if (!response.ok) throw await parseErrorResponse(response);
      if (!artifact) {
        const refreshed = await readJson<Run>(response);
        current.signal.throwIfAborted();
        client.setQueryData(['agent-run', id], refreshed);
        setFeedback(`已刷新，当前登记原件 ${refreshed.artifacts.length} 个。`);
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
      if (cause instanceof ApiError && cause.status === 503) setError(new Error('Worker 暂离线，请在恢复后重试。'));
      else if (cause instanceof ApiError && cause.status === 410) setError(new Error('原件不可用，请核对 Worker 的原数据卷或备份。'));
      else setError(cause);
    } finally {
      if (operation.current === current) operation.current = null;
      if (!current.signal.aborted) setWorking(false);
    }
  }

  const data = run.data;
  if (workerId && data && data.workerId !== workerId) return <p className="muted">此 Run 不属于当前环境。</p>;
  const trigger = receipt ?? data?.trigger;
  return (
    <div className="stack">
      <ErrorBanner error={run.error} />
      {run.isPending ? <Loading /> : null}
      {data ? (
        <>
          {data.report ? (
            <p className="run-report-body" aria-label="文本汇报" tabIndex={(data.artifacts ?? []).length ? 0 : undefined}>
              {data.report}
            </p>
          ) : !(data.artifacts ?? []).length ? (
            <p className="muted small">{activeRun[data.status] ? '等待报告' : '暂无文本汇报'}</p>
          ) : null}
          {(data.artifacts ?? []).length > 0 ? (
            <ul className="row" style={{ listStyle: 'none', padding: 0 }} aria-label="原件">
              {(data.artifacts ?? []).map((file) => (
                <li key={file.artifactId}>
                  <button
                    type="button"
                    className="btn btn-small"
                    disabled={working}
                    aria-label={`下载 ${file.name}`}
                    onClick={() => void useOriginal(file)}
                  >
                    <Icon name="download" size={14} /><span>{file.name}</span>
                  </button>
                </li>
              ))}
            </ul>
          ) : null}
          <ErrorBanner error={error} />
          {feedback ? <p className="muted small" role="status">{feedback}</p> : null}
          {receipt ? (
            <div className="muted small">
              <ResultTime value={receipt.scheduledAt ?? receipt.recordedAt} timezone={receipt.timezone} /> · {runStatus[data.status]}
            </div>
          ) : (
            <div className="card-subtle stack-sm small muted">
              <p>{triggerLabel(data.source, trigger?.ruleId ? 'event' : trigger?.scheduleId ? 'schedule' : undefined)} · {runStatus[data.status]}</p>
              <p>受理时间：<ResultTime value={data.acceptedAt} />{data.dispatchAt ? <> · 派发时间：<ResultTime value={data.dispatchAt} /></> : null}</p>
              <p>{data.profileId ? 'Profile' : 'Agent 定义'}：<code className="mono">{data.profileId ?? data.definitionId}</code> · Worker：<code className="mono">{data.workerId}</code></p>
              <p>会话：<code className="mono">{data.conversationId}</code></p>
            </div>
          )}
          {trigger && missingOriginal(trigger, data) ? (
            <FeedbackBanner tone="warning">
              未登记要求的原件。{data.revision !== undefined ? '可在交付详情中刷新索引。' : null}
            </FeedbackBanner>
          ) : null}
          {data.revision !== undefined || data.failure ? (
            <details className="card-subtle">
              <summary className="small" style={{ fontWeight: 'var(--weight-medium)' }}>交付详情</summary>
              <div className="stack-sm small" style={{ marginTop: 'var(--space-2)' }}>
                {data.revision !== undefined ? <p>执行的配置版本：r{data.revision}</p> : null}
                {data.requiredRuntimeVersion && data.requiredRuntimeVersion !== data.observedRuntimeVersion ? (
                  <p>要求的运行环境：{data.requiredRuntimeVersion} · Worker 实测：{data.observedRuntimeVersion || '未确认'}</p>
                ) : null}
                {data.failure ? <p>运行原因：{data.failure}</p> : null}
                {data.revision !== undefined ? (
                  <div>
                    <button type="button" className="btn btn-small" disabled={working} onClick={() => void useOriginal()}>
                      刷新原件索引
                    </button>
                  </div>
                ) : null}
              </div>
            </details>
          ) : null}
        </>
      ) : null}
    </div>
  );
}
