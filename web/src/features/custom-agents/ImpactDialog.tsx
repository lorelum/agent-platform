import { useQuery } from '@tanstack/react-query';
import { authedFetch, readJson, type Schemas } from '../../api/client';
import { Dialog, ErrorBanner, Loading } from '../../shared/ui';
import { scheduleLabel, type Assignment } from './api';

export function ImpactDialog({ target, busy, error, onConfirm, onCancel }: {
  target: Assignment; busy: boolean; error: unknown; onConfirm: () => void; onCancel: () => void;
}) {
  const schedules = useQuery({ queryKey: ['agent-schedules'], refetchOnMount: 'always', queryFn: async ({ signal }) =>
    readJson<Schemas['AgentSchedule'][]>(await authedFetch('/v1/agent-schedules', { scope: 'owned', signal })) });
  const rules = useQuery({ queryKey: ['agent-event-rules'], refetchOnMount: 'always', queryFn: async ({ signal }) =>
    readJson<Schemas['AgentEventRule'][]>(await authedFetch('/v1/agent-event-rules', { scope: 'owned', signal })) });
  const affected = (rule: Schemas['AgentTriggerTarget']) => rule.enabled && rule.workerId === target.workerId && rule.definitionId === target.profileId;
  const scheduleList = schedules.data?.filter(affected) ?? [];
  const eventList = rules.data?.filter(affected) ?? [];
  const loading = schedules.isFetching || rules.isFetching;
  const ready = !loading && schedules.isSuccess && rules.isSuccess;
  return <Dialog title={`从 ${target.workerName || target.workerId} 移除 ${target.name}？`} onDismiss={onCancel} dismissDisabled={busy}>
    <div className="ca-impact"><p>停止此配置的新工作，保留已绑定的 Run、历史和回执。</p>
      <ErrorBanner error={schedules.error || rules.error || error} />
      {loading ? <Loading label="正在读取自动化…" /> : ready ? <>
        {scheduleList.length + eventList.length ? <section><h4>将无法派发的自动化</h4><ul className="ca-impact-list">
          {scheduleList.map(s => <li key={s.id} title={s.id}><span>定时计划</span><strong>{scheduleLabel(s.cron)} · {s.timezone}</strong></li>)}
          {eventList.map(r => <li key={r.id} title={r.id}><span>事件规则</span><strong>{r.source} / {r.eventType}</strong></li>)}
        </ul></section> : <p className="ca-meta">没有受影响的已启用自动化。</p>}</> : <button className="btn" onClick={() => { void schedules.refetch(); void rules.refetch(); }}>重新读取影响范围</button>}
      <div className="dialog-actions"><button className="btn" disabled={busy} onClick={onCancel}>取消</button>
        <button className="btn btn-danger" disabled={!ready || busy} onClick={onConfirm}>{busy ? '移除中…' : '确认移除'}</button></div>
    </div>
  </Dialog>;
}
