import { useState } from 'react';
import { Link } from 'react-router-dom';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { ApiError, authedFetch, readJson, type Schemas } from '../../api/client';
import { ReceiptOutcome, RunResultsDialog, useRun, useTriggerHistory } from '../executions/AgentRuns';
import { dailyTime, scheduleLabel } from './api';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu, useEditorDismiss } from '../../shared/ui';

type Schedule = Schemas['AgentSchedule'];
type Rule = Schemas['AgentEventRule'];
type Assignment = Schemas['CustomAgentAssignment'];
type Kind = 'schedule' | 'event';
type Config = Schedule | Rule;
const endpoint = { schedule: '/v1/agent-schedules', event: '/v1/agent-event-rules' };
const key = { schedule: ['agent-schedules'], event: ['agent-event-rules'] };
const selection = (kind: Kind, id: string) => new URLSearchParams({ [kind === 'schedule' ? 'scheduleId' : 'ruleId']: id }).toString();

function instant(value: string, timezone: string) {
  return new Intl.DateTimeFormat('zh-CN', { timeZone: timezone, dateStyle: 'medium', timeStyle: 'short' }).format(new Date(value));
}
function inputOf(c: Config, enabled: boolean): Schemas['AgentScheduleInput'] | Schemas['AgentEventRuleInput'] {
  const target = { definitionId: c.definitionId, workerId: c.workerId, requiresReport: c.requiresReport, enabled };
  return 'cron' in c ? { ...target, input: c.input, cron: c.cron, timezone: c.timezone } : { ...target, source: c.source, eventType: c.eventType, inputTemplate: c.inputTemplate };
}
async function save(kind: Kind, id: string | undefined, body: Schemas['AgentScheduleInput'] | Schemas['AgentEventRuleInput']) {
  return readJson<Config>(await authedFetch(endpoint[kind] + (id ? `/${encodeURIComponent(id)}` : ''), {
    method: id ? 'PUT' : 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body), scope: 'owned',
  }));
}

export default function Automation({ profileId, workers }: { profileId: string; workers: Assignment[] }) {
  const [kind, setKind] = useState<Kind>('schedule');
  const [editor, setEditor] = useState<{ kind: Kind; config?: Config } | null>(null);
  const [current, setCurrent] = useState('');
  const [result, setResult] = useState<{ source: string; view: 'latest' | 'history' } | null>(null);
  const client = useQueryClient();
  const query = useQuery({ queryKey: key[kind], queryFn: async ({ signal }) => readJson<Config[]>(await authedFetch(endpoint[kind], { signal, scope: 'owned' })), refetchInterval: kind === 'schedule' ? 30_000 : false });
  const configs = (query.data ?? []).filter(c => c.definitionId === profileId);
  const selected = configs.find(c => c.id === current) ?? configs[0];
  const title = kind === 'schedule' ? '定时计划' : '事件规则';
  const toggle = useMutation({ mutationFn: ({ c, type }: { c: Config; type: Kind }) => save(type, c.id, inputOf(c, !c.enabled)),
    onSettled: (_data, _error, vars) => client.invalidateQueries({ queryKey: key[vars.type] }),
  });
  const selectedSource = selected && selection(kind, selected.id);
  return <section className="stack" aria-label="自动化">
    <div className="section-head">
      <div className="segmented-control" aria-label="触发类型">{(['schedule', 'event'] as const).map(type => <button key={type} type="button" aria-pressed={kind === type} onClick={() => { setKind(type); setCurrent(''); setResult(null); toggle.reset(); }}>{type === 'schedule' ? '定时计划' : '事件规则'}</button>)}</div>
      {workers.length ? <button type="button" className="btn btn-primary" onClick={() => setEditor({ kind })}><Icon name="plus" size={15} />添加{title}</button>
        : <Link className="btn" to="?tab=automation&panel=workers"><Icon name="server" size={15} />选择使用环境</Link>}
    </div>
    <ErrorBanner error={query.error ?? toggle.error} />
    {query.isPending ? <Loading /> : query.data && (configs.length ? <div className="table-scroll"><table className="table">
      <thead><tr><th>{kind === 'schedule' ? '运行时间' : '事件'}</th><th>Worker</th><th>规则状态</th><th>{kind === 'schedule' ? '下次触发' : '来源'}</th><th>操作</th></tr></thead>
      <tbody>{configs.map(c => <tr key={c.id} className={configs.length > 1 && c.id === selected?.id ? 'automation-current' : undefined}><td>{'cron' in c ? <><strong>{scheduleLabel(c.cron)}</strong><div className="resource-meta">{c.timezone}</div></> : c.eventType}</td>
        <td>{workers.find(w => w.workerId === c.workerId)?.workerName ?? c.workerId}</td><td>{c.enabled ? '已启用' : '已暂停'}</td><td>{'cron' in c ? c.nextDue ? instant(c.nextDue, c.timezone) : '—' : c.source}</td>
        <td className="table-actions"><div className="row"><button className="btn btn-ghost btn-small" onClick={() => { setCurrent(c.id); setResult({ source: selection(kind, c.id), view: 'latest' }); }}>查看结果</button><button className="btn btn-ghost btn-small" onClick={() => setEditor({ kind, config: c })}>编辑</button><button className="btn btn-small" disabled={toggle.isPending} onClick={() => toggle.mutate({ c, type: kind })}>{c.enabled ? '暂停' : '恢复'}</button></div></td></tr>)}</tbody>
    </table></div> : <EmptyState icon="terminal"><strong>暂无{title}</strong></EmptyState>)}
    {selectedSource && <LastResult key={selectedSource} source={selectedSource}
      view={result?.source === selectedSource ? result.view : undefined}
      openHistory={() => setResult({ source: selectedSource, view: 'history' })} close={() => setResult(null)} />}
    {editor && <ConfigEditor kind={editor.kind} config={editor.config} profileId={profileId} workers={workers} onClose={() => setEditor(null)} onSaved={async c => {
      setCurrent(c.id); setEditor(null); await client.invalidateQueries({ queryKey: key[editor.kind] });
    }} />}
  </section>;
}

function LastResult({ source, view, openHistory, close }: {
  source: string; view?: 'latest' | 'history'; openHistory: () => void; close: () => void;
}) {
  const history = useTriggerHistory(source, null, true);
  const t = history.data?.triggers[0];
  const runId = t?.runId;
  const run = useRun(runId);
  return <section className="run-latest" aria-label="上次触发">
    <div className="run-latest-row">
      <h3>上次触发</h3>
      {t ? <ReceiptOutcome trigger={t} run={run.data} /> : history.isPending ? <Loading /> : history.data && <span className="muted">暂无回执</span>}
      <div className="run-result-actions">
        <button type="button" className="btn btn-ghost btn-small" onClick={openHistory}>全部触发记录</button>
      </div>
    </div>
    <ErrorBanner error={history.error ?? run.error} />
    {view && (view === 'latest' && !history.data
      ? <Dialog title="运行结果" onDismiss={close}>{history.isPending ? <Loading /> : <ErrorBanner error={history.error} />}</Dialog>
      : <RunResultsDialog source={source} initialReceipt={view === 'latest' && t?.runId ? t : undefined} onClose={close} />)}
  </section>;
}

function ConfigEditor({ kind, config, workers, profileId, onClose, onSaved }: { kind: Kind; config?: Config; workers: Assignment[]; profileId: string; onClose: () => void; onSaved: (c: Config) => Promise<void> }) {
  const schedule = config && 'cron' in config ? config : undefined;
  const rule = config && 'source' in config ? config : undefined;
  const [workerId, setWorker] = useState(config?.workerId ?? workers[0]?.workerId ?? '');
  const [input, setInput] = useState(schedule?.input ?? rule?.inputTemplate ?? '');
  const [enabled, setEnabled] = useState(config?.enabled ?? true);
  const [report, setReport] = useState(config?.requiresReport ?? false);
  const [cron, setCron] = useState(schedule?.cron ?? '0 9 * * *');
  const [daily, setDaily] = useState(!!dailyTime(cron));
  const [clock, setClock] = useState(dailyTime(cron) || '09:00');
  const [timezone, setZone] = useState(schedule?.timezone ?? 'Asia/Shanghai');
  const [source, setSource] = useState(rule?.source ?? '');
  const [eventType, setType] = useState(rule?.eventType ?? '');
  const [dirty, setDirty] = useState(false);
  const client = useQueryClient();
  const submit = useMutation({ mutationFn: () => {
    const common = { workerId, definitionId: profileId, enabled, requiresReport: report };
    const [hour, minute] = clock.split(':').map(Number);
    return save(kind, config?.id, kind === 'schedule' ? { ...common, input, cron: daily ? `${minute} ${hour} * * *` : cron, timezone } : { ...common, source, eventType, inputTemplate: input });
  }, onSuccess: onSaved, onError: () => client.invalidateQueries({ queryKey: key[kind] }) });
  const uncertain = !config && submit.isError && (!(submit.error instanceof ApiError) || submit.error.status === 0 || submit.error.status >= 500);
  const { dismiss, protection } = useEditorDismiss(dirty && !uncertain, submit.isPending, onClose);
  return <Dialog title={`${config ? '编辑' : '添加'}${kind === 'schedule' ? '定时计划' : '事件规则'}`} onDismiss={dismiss} dismissDisabled={submit.isPending}>
    {protection}<form className="stack" onChange={() => setDirty(true)} onSubmit={e => { e.preventDefault(); if (!submit.isPending && !uncertain) submit.mutate(); }}>
      <div className="form-field"><span>Worker</span><SelectMenu ariaLabel="Worker" value={workerId} placeholder="尚未分配" disabled={submit.isPending} onChange={value => { setWorker(value); setDirty(true); }}
        options={[...(workerId && !workers.some(w => w.workerId === workerId) ? [{ value: workerId, label: `${workerId}（已移除）` }] : []), ...workers.map(w => ({ value: w.workerId, label: w.workerName || w.workerId, note: w.workerId }))]} /></div>
      {kind === 'schedule' ? <><div className="form-grid"><div className="form-field"><span>运行频率</span><SelectMenu ariaLabel="运行频率" value={daily ? 'daily' : 'cron'} options={[{ value: 'daily', label: '每天' }, { value: 'cron', label: '自定义 cron' }]} onChange={value => { setDaily(value === 'daily'); setDirty(true); }} /></div>
      {daily ? <label className="form-field">运行时间<input type="time" required value={clock} onChange={e => setClock(e.target.value)} /></label> : <label className="form-field">五段 cron<input required value={cron} onChange={e => setCron(e.target.value)} /></label>}</div>
      <label className="form-field">IANA 时区<input required value={timezone} onChange={e => setZone(e.target.value)} placeholder="Asia/Shanghai" /></label></> : <div className="form-grid">
        <label className="form-field">来源<input required disabled={!!rule} value={source} onChange={e => setSource(e.target.value)} /></label><label className="form-field">事件类型<input required value={eventType} onChange={e => setType(e.target.value)} /></label></div>}
      <label className="form-field">{kind === 'schedule' ? '任务指令' : '输入模板'}<textarea required rows={4} value={input} onChange={e => setInput(e.target.value)} placeholder={kind === 'event' ? '整理事件：{{payload.summary}}' : '说明本次任务和需要的交付物'} /></label>
      {rule && <div className="resource-meta">Webhook：<code>/v1/agent-webhooks/{rule.id}</code> · 签名 Secret 引用：<code>{rule.secretRef}</code></div>}
      <label><input type="checkbox" checked={report} onChange={e => setReport(e.target.checked)} /> 要求 Markdown 原件</label>
      <label><input type="checkbox" checked={enabled} onChange={e => setEnabled(e.target.checked)} /> 启用此{kind === 'schedule' ? '计划' : '规则'}</label>
      <ErrorBanner error={submit.error} />{uncertain && <p role="status">提交结果未知。请关闭并核对列表，避免重复创建。</p>}
      <div className="dialog-actions"><button type="button" className="btn" onClick={dismiss} disabled={submit.isPending}>关闭</button><button className="btn btn-primary" disabled={uncertain || submit.isPending || !workerId || (enabled && !workers.some(w => w.workerId === workerId))}>{submit.isPending ? '保存中…' : '保存'}</button></div>
    </form>
  </Dialog>;
}
