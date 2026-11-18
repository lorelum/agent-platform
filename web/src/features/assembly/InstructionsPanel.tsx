import { useEffect, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { listInstructions } from './instructions-api';
import { Dialog, ErrorBanner, Field, Icon, SelectMenu } from '../../shared/ui';
import { useInjectionProgress } from './useInjectionProgress';
import { AcceptedResourceTags, ResourcePicker } from './ResourceLibrary'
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
 const client = useQueryClient();
 const current = useQuery({
  queryKey: ['worker-instructions', id],
  queryFn: async () => readJson<Schemas['WorkerInstructions']>(await authedFetch(`/v1/containers/${id}/instructions`)),
  enabled: !lockedInstruction,
  refetchInterval: (query) => query.state.data?.items.some((item) => item.instruction && ['accepted', 'dispatched'].includes(item.instruction.status)) ? 1000 : false,
 });
 const [selected, setSelected] = useState('');
 const [preview, setPreview] = useState<Schemas['InstructionConfirmation'] | null>(null);
 const [busy, setBusy] = useState(false);
 const [error, setError] = useState<unknown>(null);
 const [uncertain, setUncertain] = useState(false);
 const [clearAgent, setClearAgent] = useState<Agent | null>(null);
 const progress = useInjectionProgress(id, 'instructions', { busy, failed: error !== null, uncertain, onBusyChange });
 const operationStatus = progress.operation?.status;
 useEffect(() => {
  if (operationStatus && !['accepted', 'dispatched'].includes(operationStatus)) void client.invalidateQueries({ queryKey: ['worker-instructions', id] });
 }, [client, id, operationStatus]);
 async function prepareClear(agent: Agent) {
  if (!running || busy || uncertain) return;
  setBusy(true); setError(null);
  try { setPreview(await readJson<Schemas['InstructionConfirmation']>(await authedFetch(`/v1/containers/${id}/instructions/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent, clear: true, reload: true }) }))); }
  catch (err) { setError(err); } finally { setBusy(false); }
 }
 async function apply(agent: Agent, configId?: string, clearPreview?: Schemas['InstructionConfirmation']) {
  if (!running || busy || uncertain || (progress.operation && !clearPreview)) return;
  setClearAgent(clearPreview ? agent : null);
  setBusy(true); setError(null); progress.reset();
  let submitting = false;
  try {
   const prepared = clearPreview ?? await readJson<Schemas['InstructionConfirmation']>(await authedFetch(`/v1/containers/${id}/instructions/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent, configId, clear: false, reload: true }) }));
   submitting = true;
   const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(`/v1/containers/${id}/instructions`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent, configId, clear: !!clearPreview, reload: true, confirmation: prepared.confirmation }) }));
   progress.start(operation);
  } catch (err) {
   setError(err);
   setUncertain(submitting && !(err instanceof ApiError && err.status >= 400 && err.status < 500));
  } finally { setBusy(false); setPreview(null); }
 }
 const available = (lockedInstruction ? [lockedInstruction] : profiles.data?.items ?? []).filter((p) => agents.includes(p.agent));
 const choice = available.find((p) => p.id === (lockedInstruction?.id ?? selected));
 const configured = current.data?.items.filter((item) => agents.includes(item.agent) && item.instruction) ?? [];
 return <section className={lockedInstruction ? 'stack' : 'card env-apply'}>
  {!lockedInstruction ? <div className="section-head"><h3>用户指令</h3></div> : null}
  {!lockedInstruction ? <div className="env-stage-grid">{configured.map((item) => item.instruction ? <Field label={`${item.agent === 'omp' ? 'OMP' : 'Codex'} · AGENTS.md`} key={item.agent}>
   <div className="env-stage"><span>{item.instruction.name}</span>
    <span className={`badge badge-${item.instruction.status === 'succeeded' ? 'ok' : item.instruction.status === 'failed' ? 'error' : 'warn'}`}>{item.instruction.status === 'succeeded' ? '注入成功' : item.instruction.status === 'failed' ? '注入失败' : item.instruction.status === 'accepted' || item.instruction.status === 'dispatched' ? '注入中' : '结果未知'}</span>
   </div>
  </Field> : null)}</div> : null}
  {!lockedInstruction ? <AcceptedResourceTags kind="instruction" worker={id} agents={agents} /> : null}
  <ErrorBanner error={error ?? (!lockedInstruction ? current.error ?? profiles.error : null)} />
  <p className="muted">将完整覆盖目标 Agent 的用户 AGENTS.md，本地修改会丢失；并中断、重载该 Agent 的未归档顶层会话，不自动续跑。</p>
  <div className="assembly-controls">
   {!lockedInstruction ? <div className="form-field"><span>目标配置</span><div className="row"><ResourcePicker kind="instruction" worker={id} agents={agents} disabled={!running || busy || progress.pending}>{(close) => <div className="stack"><ErrorBanner error={profiles.error} /><SelectMenu ariaLabel="用户指令配置" value={selected} disabled={busy || progress.pending} onChange={(value) => { setSelected(value); progress.reset(); setError(null); close(); }} placeholder="选择命名配置" searchable searchPlaceholder="搜索名称或 ID" options={available.map((p) => ({ value: p.id, label: `${p.name} · ${p.agent === 'omp' ? 'OMP' : 'Codex'}`, searchText: `${p.name} ${p.id} ${p.agent}`, note: `v${p.revision}` }))} />{!available.length ? <p className="muted">暂无个人配置，也可以直接选用团队共享指令。</p> : null}</div>}</ResourcePicker><span className="resource-meta">{choice?.name ?? '尚未选择'}</span></div></div> : null}
   <div className={lockedInstruction ? 'dialog-actions' : 'skill-actions'}>
    {onCancel ? <button type="button" className="btn" disabled={progress.pending} onClick={onCancel}>取消</button> : null}
    <button type="button" className="btn btn-primary operation-feedback" data-state={clearAgent ? 'idle' : progress.feedbackState} aria-live="polite" aria-busy={!clearAgent && progress.pending} title={clearAgent ? undefined : progress.description} disabled={!running || !choice || progress.pending || uncertain || !!progress.operation} onClick={() => { if (choice) void apply(choice.agent, choice.id); }}><Icon name="upload" size={14} />{(!clearAgent ? progress.label : null) ?? (lockedInstruction ? '注入并重载' : '覆盖并重载')}</button>
   </div>
  </div>
  {!lockedInstruction ? <div className="assembly-secondary-actions"><span className="resource-meta">清除用户文件</span><div className="skill-actions">
   {(['codex', 'omp'] as const).filter((a) => agents.includes(a)).map((agent) => <button type="button" key={agent} className="btn btn-ghost btn-small operation-feedback" data-state={clearAgent === agent ? progress.feedbackState : 'idle'} aria-live="polite" aria-busy={clearAgent === agent && progress.pending} title={clearAgent === agent ? progress.description : undefined} disabled={!running || progress.pending || uncertain || progress.state === 'unknown'} onClick={() => void prepareClear(agent)}><Icon name="trash" size={14} />{clearAgent === agent && progress.label ? progress.label.replace('注入', '清除') : `清除 ${agent} 并重载`}</button>)}
  </div></div> : null}
  {preview ? <Dialog title="确认清除用户指令" onDismiss={() => setPreview(null)} dismissDisabled={busy}><div className="stack">
   <p>目标：{preview.agent} · <code>{preview.path}</code></p><p>只删除这个用户指令文件，不清除项目、其他原生来源或历史上下文。</p>
   <p className="muted">{preview.warning}</p>
   {preview.reload ? <p>将中断并重载 {preview.agent} 的未归档顶层会话，不自动续跑。</p> : null}
   <div className="dialog-actions">
    <button type="button" className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button>
    <button type="button" className="btn btn-danger" disabled={busy} onClick={() => void apply(preview.agent, undefined, preview)}>确认清除并重载</button>
   </div>
  </div></Dialog> : null}
 </section>;
}

export function InitialInstructions({ agents, value, onChange }: { agents: string[]; value: Schemas['CreateContainerRequest']['instructions']; onChange: (value: NonNullable<Schemas['CreateContainerRequest']['instructions']>) => void }) {
 const profiles = useQuery({ queryKey: ['instructions'], queryFn: listInstructions });
 const [loading, setLoading] = useState(false);
 const [error, setError] = useState<unknown>(null);
 const [preview, setPreview] = useState<Schemas['InstructionPreview'] | null>(null);
 const available = profiles.data?.items.filter((p) => agents.includes(p.agent)) ?? [];
 async function select(id: string, currentId: string) {
  if (id === currentId || loading) return;
  setError(null);
  if (!id) {
   onChange((value ?? []).filter((selection) => selection.configId !== currentId));
   return;
  }
  setLoading(true);
  try {
   setPreview(await readJson<Schemas['InstructionPreview']>(await authedFetch(`/v1/instructions/${encodeURIComponent(id)}/preview`, { method: 'POST' })));
  } catch (err) {
   setError(err);
  } finally {
   setLoading(false);
  }
 }
 return <div className="form-field">
  <span>首次用户指令</span>
  <div className="env-instruction-pickers">
   {agents.map((agent) => {
    const entries = available.filter((profile) => profile.agent === agent);
    const currentId = value?.find((selection) => entries.some((profile) => profile.id === selection.configId))?.configId ?? '';
    const label = agent === 'codex' ? 'Codex' : 'OMP';
    return <div className="form-field" key={agent}>
     <span className="resource-meta">{label}</span>
     <SelectMenu ariaLabel={`${label} 首次用户指令`} value={currentId} popupClassName="env-create-picker env-create-picker-optional"
      disabled={loading || profiles.isPending}
      options={[{ value: '', label: '不注入' }, ...entries.map((profile) => ({ value: profile.id, label: profile.name }))]}
      onChange={(id) => void select(id, currentId)} />
    </div>;
   })}
  </div>
  <ErrorBanner error={error ?? profiles.error} />
  {preview ? <Dialog title="确认首次用户指令" onDismiss={() => setPreview(null)}><div className="stack"><p>{preview.snapshot?.name} · {preview.agent} · <code>{preview.path}</code></p><pre>{preview.snapshot?.content === '' ? '（空文件，不删除）' : preview.snapshot?.content}</pre><button type="button" className="btn btn-primary" disabled={!agents.includes(preview.agent)} onClick={() => {
   const other = (value ?? []).filter((v) => profiles.data?.items.find((p) => p.id === v.configId)?.agent !== preview.agent);
   onChange([...other, { configId: preview.configId ?? '', confirmation: preview.confirmation }]); setPreview(null);
  }}>确认首次覆盖</button></div></Dialog> : null}
 </div>;
}
