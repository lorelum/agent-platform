import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Info } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { listInstructions } from './instructions-api';
import { Dialog, ErrorBanner, Field, Icon, SelectMenu } from '../../shared/ui';
import { AssemblyReload, AssemblyReloadChoice, assemblyReloadSummary } from './AssemblyReload';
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
 const [reload, setReload] = useState(false);
 const [preview, setPreview] = useState<Schemas['InstructionConfirmation'] | null>(null);
 const [busy, setBusy] = useState(false);
 const [error, setError] = useState<unknown>(null);
 const [uncertain, setUncertain] = useState(false);
 const [clearAgent, setClearAgent] = useState<Agent | null>(null);
 const progress = useInjectionProgress(id, { busy, uncertain, onBusyChange });
 const current = useQuery({
  queryKey: ['worker-instructions', id],
  queryFn: async ({ signal }) => readJson<Schemas['WorkerInstructions']>(await authedFetch(`/v1/containers/${encodeURIComponent(id)}/instructions`, { signal: AbortSignal.any([signal, AbortSignal.timeout(10_000)]) })),
  enabled: !lockedInstruction && !progress.tracking,
  refetchInterval: (query) => !query.state.error && query.state.data?.items.some((item) => ['accepted', 'dispatched'].includes(item.status)) ? 1000 : false,
 });
 const blocked = !running || progress.pending || progress.state === 'unknown' || (!lockedInstruction && current.data?.items.some((item) => ['accepted', 'dispatched'].includes(item.status)));
 async function prepare(agent: Agent, configId?: string) {
  if (blocked) return;
  setBusy(true); setError(null);
  try {
   setPreview(await readJson<Schemas['InstructionConfirmation']>(await authedFetch(`/v1/containers/${id}/instructions/preview`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ agent, configId, clear: configId === undefined, reload }),
   })));
  } catch (err) { setError(err); }
  finally { setBusy(false); }
 }
 async function apply() {
  if (!preview || blocked) return;
  const { agent, configId, clear, reload, confirmation } = preview;
  setClearAgent(clear ? agent : null);
  setBusy(true); setError(null); progress.reset();
  try {
   const operation = await readJson<Schemas['InjectionOperation']>(await authedFetch(`/v1/containers/${id}/instructions`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ agent, configId, clear, reload, confirmation }),
   }));
   progress.start(operation);
   if (!['accepted', 'dispatched'].includes(operation.status) && !lockedInstruction) void current.refetch();
  } catch (err) {
   setError(err);
   setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500 && err.status !== 408));
  } finally { setBusy(false); setPreview(null); }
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
  <div className="banner banner-hint"><Info size={16} aria-hidden="true" /><span>应用会完整覆盖所选 Agent 的用户 AGENTS.md，本地修改会丢失。</span></div>
  <div className="assembly-controls">
   {!lockedInstruction ? <div className="form-field"><span>目标配置</span><SelectMenu ariaLabel="用户指令配置" value={selected} disabled={!running || progress.pending || !!preview} onChange={(value) => { setSelected(value); setError(null); }} placeholder="选择命名配置" searchable searchPlaceholder="搜索名称或 ID" options={available.map((p) => ({ value: p.id, label: `${p.name} · ${p.agent === 'omp' ? 'OMP' : 'Codex'}`, searchText: `${p.name} ${p.id} ${p.agent}`, note: `v${p.revision}` }))} /></div> : null}
   <AssemblyReload reload={reload} disabled={!running || progress.pending || !!preview} onChange={setReload} />
   <div className={lockedInstruction ? 'dialog-actions' : 'skill-actions'}>
    {onCancel ? <button type="button" className="btn" disabled={busy} onClick={onCancel}>{progress.operation ? '关闭' : '取消'}</button> : null}
    <button type="button" className="btn btn-primary" disabled={blocked || !choice || !!preview} onClick={() => { if (choice) void prepare(choice.agent, choice.id); }}><Icon name="upload" size={14} />预览覆盖</button>
   </div>
  </div>
  {!lockedInstruction ? <div className="assembly-secondary-actions"><span className="resource-meta">清除用户文件</span><div className="skill-actions">
   {(['codex', 'omp'] as const).filter((agent) => agents.includes(agent)).map((agent) => <button type="button" key={agent} className="btn btn-ghost btn-small" disabled={blocked || !!preview} onClick={() => void prepare(agent)}><Icon name="trash" size={14} />预览清除 {agent}</button>)}
  </div></div> : null}
  {progress.pending || progress.operation || progress.state === 'unknown' ? <div className="application-feedback" role="status">
   {progress.pending ? <span>{busy ? (preview ? '正在提交…' : '正在生成预览…') : '已受理，正在回读文件与重载结果…'}</span> : <>
    <span>{progress.fileStatus === 'succeeded' ? (clearAgent ? '文件已清除' : '文件已写入') : progress.fileStatus === 'failed' ? '文件操作失败' : '文件结果未知'}</span>
    {progress.reloadRequested && progress.fileStatus !== 'failed' ? <span>{assemblyReloadSummary(progress.reloadStatus)}</span> : null}
    <span>原生指令采用未确认。</span>
    {progress.operation?.reason ? <span>{progress.operation.reason}</span> : null}
    {progress.description ? <span>{progress.description}</span> : null}
   </>}
  </div> : null}
  {progress.state === 'unknown' ? <button type="button" className="btn btn-small" disabled={current.isFetching} onClick={() => { if (!progress.readBack()) void current.refetch(); }}>{current.isFetching ? '回读中…' : '回读文件与操作状态'}</button> : null}
  {preview ? <Dialog title={preview.clear ? '确认清除用户指令' : '确认覆盖用户指令'} onDismiss={() => setPreview(null)} dismissDisabled={busy}><div className="stack">
   <p>目标：{preview.agent} · <code>{preview.path}</code></p>
   {preview.clear ? <p>仅删除这个用户指令文件。项目、其他原生来源和历史上下文会保留。</p> : preview.snapshot ? <>
    <p>{preview.snapshot.name}</p>
    {preview.snapshot.content ? <pre className="env-code-block">{preview.snapshot.content}</pre> : <p className="muted">将写入空文件。</p>}
   </> : null}
   {preview.warning ? <p className="muted">{preview.warning}</p> : null}
   <AssemblyReloadChoice reload={preview.reload} clear={preview.clear} />
   <div className="dialog-actions">
    <button type="button" className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button>
    <button type="button" className={preview.clear ? 'btn btn-danger' : 'btn btn-primary'} disabled={blocked} onClick={() => void apply()}>{busy ? '提交中…' : preview.clear ? '确认清除' : '确认覆盖'}</button>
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
