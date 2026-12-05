import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Info } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { listInstructions } from './instructions-api';
import { ErrorBanner, Field, Icon, SelectMenu } from '../../shared/ui';
import { assemblyReloadSummary } from './AssemblyReload';
import { useInjectionProgress } from './useInjectionProgress';
import './skills.css';

type Agent = 'codex' | 'omp';
export function InstructionsPanel({ id, running, agents, lockedInstruction, onBusyChange, onCancel }: {
 id: string;
 running: boolean;
 agents: string[];
 lockedInstruction?: Schemas['Instruction'];
 onBusyChange?: (busy: boolean) => void;
 onCancel?: () => void;
}) {
 const profiles = useQuery({ queryKey: ['instructions'], queryFn: listInstructions, enabled: !lockedInstruction });
 const [selected, setSelected] = useState('');
 const [busy, setBusy] = useState(false);
 const [error, setError] = useState<unknown>(null);
 const [uncertain, setUncertain] = useState(false);
 const [clearAgent, setClearAgent] = useState<Agent | null>(null);
 const progress = useInjectionProgress(id, { busy, uncertain, onBusyChange });
 const path = `/v1/containers/${encodeURIComponent(id)}/instructions`;
 const current = useQuery({
  queryKey: ['worker-instructions', id],
  queryFn: async ({ signal }) => readJson<Schemas['WorkerInstructions']>(await authedFetch(path, { signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) })),
  enabled: !lockedInstruction && !progress.tracking,
  refetchInterval: (query) => !query.state.error && query.state.data?.items.some((item) => ['accepted', 'dispatched'].includes(item.status)) ? 1000 : false,
 });
 const blocked = !running || progress.pending || progress.state === 'unknown' || (!lockedInstruction && current.data?.items.some((item) => ['accepted', 'dispatched'].includes(item.status)));
 async function apply(agent: Agent, configId?: string) {
  if (blocked) return;
  const request = { agent, configId, clear: configId === undefined, reload: true };
  const init = { method: 'POST', headers: { 'Content-Type': 'application/json' } };
  setBusy(true); setError(null);
  try {
   const { confirmation } = await readJson<Schemas['InstructionConfirmation']>(await authedFetch(`${path}/preview`, { ...init, body: JSON.stringify(request) }));
   setClearAgent(request.clear ? agent : null);
   progress.reset();
   try {
    const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(path, { ...init, body: JSON.stringify({ ...request, confirmation }) }));
    progress.start(operation);
    if (!['accepted', 'dispatched'].includes(operation.status) && !lockedInstruction) void current.refetch();
   } catch (err) {
    setError(err);
    setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408));
   }
  } catch (err) { setError(err); }
  finally { setBusy(false); }
 }
 const available = (lockedInstruction ? [lockedInstruction] : profiles.data?.items ?? []).filter((p) => agents.includes(p.agent));
 const choice = available.find((p) => p.id === (lockedInstruction?.id ?? selected));
 const configured = current.data?.items.filter((item) => agents.includes(item.agent) && item.instruction) ?? [];
 return <section className={lockedInstruction ? 'stack' : 'card env-apply'}>
  {!lockedInstruction ? <div className="section-head"><h3>用户指令</h3></div> : null}
  {(!lockedInstruction || uncertain) && configured.length ? <div className="env-stage-grid">{configured.map((item) => item.instruction ? <Field label={`${item.agent === 'omp' ? 'OMP' : 'Codex'} · AGENTS.md`} key={item.agent}>
   <div className="env-stage"><span>{item.instruction.name}</span>
    <span className={`badge badge-${item.instruction.status === 'succeeded' ? 'ok' : item.instruction.status === 'failed' ? 'error' : 'warn'}`}>{item.instruction.status === 'succeeded' ? '文件已写入' : item.instruction.status === 'failed' ? '文件操作失败' : item.instruction.status === 'accepted' || item.instruction.status === 'dispatched' ? '文件处理中' : '文件结果未知'}</span>
   </div>
  </Field> : null)}</div> : null}
  <ErrorBanner error={error ?? (uncertain || !lockedInstruction ? current.error ?? profiles.error : null)} />
  <div className="banner banner-hint"><Info size={16} aria-hidden="true" /><span>注入会完整覆盖所选 Agent 的用户 AGENTS.md，本地修改会丢失。覆盖或清除后会请求重载。</span></div>
  <div className="assembly-controls">
   {!lockedInstruction ? <div className="form-field"><span>目标配置</span><SelectMenu ariaLabel="用户指令配置" value={selected} disabled={blocked} onChange={(value) => { setSelected(value); setError(null); }} placeholder="选择命名配置" searchable searchPlaceholder="搜索名称或 ID" options={available.map((p) => ({ value: p.id, label: `${p.name} · ${p.agent === 'omp' ? 'OMP' : 'Codex'}`, searchText: `${p.name} ${p.id} ${p.agent}`, note: `v${p.revision}` }))} /></div> : null}
   <div className={lockedInstruction ? 'dialog-actions' : 'skill-actions'}>
    {onCancel ? <button type="button" className="btn" disabled={busy} onClick={onCancel}>{progress.operation || uncertain ? '关闭' : '取消'}</button> : null}
    <button type="button" className="btn btn-primary" aria-busy={busy} disabled={blocked || !choice} onClick={() => { if (choice) void apply(choice.agent, choice.id); }}><Icon name="upload" size={14} />确认覆盖并注入</button>
   </div>
  </div>
  {!lockedInstruction ? <div className="assembly-secondary-actions"><span className="resource-meta">仅删除所选 Agent 的用户 AGENTS.md，保留项目及其他原生来源。</span><div className="skill-actions">
   {(['codex', 'omp'] as const).filter((agent) => agents.includes(agent)).map((agent) => <button type="button" key={agent} className="btn btn-danger btn-small" disabled={blocked} onClick={() => void apply(agent)}><Icon name="trash" size={14} />确认清除 {agent}</button>)}
  </div></div> : null}
  {progress.pending || progress.operation || progress.state === 'unknown' ? <div className="application-feedback" role="status">
   {progress.pending ? <span>{busy ? '正在提交…' : '已受理，正在回读文件与重载结果…'}</span> : <>
    <span>{progress.fileStatus === 'succeeded' ? (clearAgent ? '文件已清除' : '文件已写入') : progress.fileStatus === 'failed' ? '文件操作失败' : '文件结果未知'}</span>
    {progress.reloadRequested && progress.fileStatus !== 'failed' ? <span>{assemblyReloadSummary(progress.reloadStatus)}</span> : null}
    <span>原生指令采用未确认。</span>
    {progress.operation?.reason ? <span>{progress.operation.reason}</span> : null}
    {progress.description ? <span>{progress.description}</span> : null}
   </>}
  </div> : null}
  {progress.state === 'unknown' ? <button type="button" className="btn btn-small" disabled={current.isFetching} onClick={() => { if (!progress.readBack()) void current.refetch(); }}>{current.isFetching ? '回读中…' : '回读文件与操作状态'}</button> : null}
 </section>;
}

export function InitialInstructions({ agents, value, onChange, disabled }: { agents: string[]; value: Partial<Record<string, string>>; onChange: (agent: string, id: string) => void; disabled: boolean }) {
 const profiles = useQuery({ queryKey: ['instructions'], queryFn: listInstructions });
 return <div className="form-field">
  <span>首次用户指令</span>
  <div className="env-instruction-pickers">
   {agents.map((agent) => {
    const entries = profiles.data?.items.filter((profile) => profile.agent === agent) ?? [];
    const currentId = value[agent] ?? '';
    const label = agent === 'codex' ? 'Codex' : 'OMP';
    return <div className="form-field" key={agent}>
     <span className="resource-meta">{label}</span>
     <SelectMenu ariaLabel={`${label} 首次用户指令`} value={currentId} popupClassName="env-create-picker env-create-picker-optional"
      disabled={disabled || profiles.isPending || profiles.isError}
      options={[{ value: '', label: '不注入' }, ...entries.map((profile) => ({ value: profile.id, label: profile.name }))]}
      onChange={(id) => onChange(agent, id)} />
    </div>;
   })}
  </div>
  <ErrorBanner error={profiles.error} />
 </div>;
}
