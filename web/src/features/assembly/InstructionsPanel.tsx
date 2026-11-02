import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { listInstructions } from './instructions-api';
import { Dialog, ErrorBanner, Field, Icon, SelectMenu, StatusBadge } from '../../shared/ui';
import { NativeResults } from './SkillsPanel';

type Agent = 'codex' | 'omp';
export function InstructionsPanel({ id, running, agents, lockedInstruction }: { id: string; running: boolean; agents: string[]; lockedInstruction?: Schemas['Instruction'] }) {
 const profiles = useQuery({ queryKey: ['instructions'], queryFn: listInstructions, enabled: !lockedInstruction });
 const state = useQuery({ queryKey: ['worker-instructions', id], queryFn: async () => readJson<{ items: Schemas['WorkerInstruction'][] }>(await authedFetch(`/v1/containers/${id}/instructions`)), refetchInterval: (query) => query.state.data?.items.some((s) => ['accepted', 'dispatched'].includes(s.operation.status)) ? 2000 : false });
 const [selected, setSelected] = useState('');
 const [preview, setPreview] = useState<Schemas['InstructionPreview'] | null>(null);
 const [busy, setBusy] = useState(false);
 const [error, setError] = useState<unknown>(null);
 const [uncertain, setUncertain] = useState(false);
 async function prepare(agent: Agent, clear: boolean, configId?: string) {
  setBusy(true); setError(null);
  try { setPreview(await readJson<Schemas['InstructionPreview']>(await authedFetch(`/v1/containers/${id}/instructions/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent, configId, clear, reload: true }) }))); }
  catch (err) { setError(err); } finally { setBusy(false); }
 }
 const available = (lockedInstruction ? [lockedInstruction] : profiles.data?.items ?? []).filter((p) => agents.includes(p.agent));
 const choice = available.find((p) => p.id === (lockedInstruction?.id ?? selected));
 return <section className={lockedInstruction ? 'stack' : 'card stack'}><div className="section-head"><h3>{lockedInstruction ? '注入设置' : '用户指令'}</h3><button type="button" className="btn btn-ghost btn-small" disabled={busy || state.isFetching} onClick={() => void state.refetch()}><Icon name="refresh" size={14} className={state.isFetching ? 'spin' : undefined} /> 刷新状态</button></div>
  <div className="assembly-controls">
   {!lockedInstruction ? <div className="form-field"><span>配置</span><SelectMenu ariaLabel="用户指令配置" value={selected} onChange={setSelected} placeholder="选择命名配置" searchable searchPlaceholder="搜索名称或 ID" options={available.map((p) => ({ value: p.id, label: `${p.name} · ${p.agent === 'omp' ? 'OMP' : 'Codex'}`, searchText: `${p.name} ${p.id} ${p.agent}`, note: `v${p.revision}` }))} /></div> : null}
   <div className="skill-actions"><button className="btn btn-primary" disabled={!running || !choice || busy} onClick={() => { if (choice) void prepare(choice.agent, false, choice.id); }}><Icon name="upload" size={14} />{lockedInstruction ? '注入并重载' : '覆盖并重载'}</button></div>
  </div>
  {!lockedInstruction ? <div className="assembly-secondary-actions"><span className="resource-meta">清除用户文件</span><div className="skill-actions">
   {(['codex', 'omp'] as const).filter((a) => agents.includes(a)).map((agent) => <button key={agent} className="btn btn-ghost btn-small" disabled={!running || busy} onClick={() => void prepare(agent, true)}><Icon name="trash" size={14} />清除 {agent === 'codex' ? 'Codex' : 'OMP'} 并重载</button>)}
  </div></div> : null}
  <ErrorBanner error={error ?? profiles.error ?? state.error} />
  {uncertain ? <div className="application-feedback" role="status"><StatusBadge value="unknown" /><span className="resource-meta">请刷新核对后再操作</span></div> : null}
  {state.data?.items.map(({ agent, initial, operation }) => <details key={agent} open className="skill-results">
   <summary><span className="badge">{agent === 'codex' ? 'Codex' : 'OMP'}</span>{initial ? '首次配置' : '最近应用'}<StatusBadge value={operation.status} /></summary>
   <div className="skill-results-body stack">
    <div className="env-facts">
     <Field label="操作">{operation.clear ? '清除用户文件' : '覆盖用户文件'}</Field>
     <Field label="文件写入"><StatusBadge value={operation.file} /></Field>
     <Field label="原生采用"><StatusBadge value={operation.adoption} /></Field>
    </div>
    {operation.reason ? <p className="muted">{operation.reason}</p> : null}
    {operation.reload ? <NativeResults value={operation.native ? { [agent]: operation.native } : null} /> : <div className="row"><span className="badge">未主动 Reload</span></div>}
   </div>
  </details>)}
  {preview ? <Dialog title={preview.clear ? '确认清除用户指令' : '确认覆盖用户指令'} onDismiss={() => setPreview(null)} dismissDisabled={busy}><div className="stack">
   <p>目标：{preview.agent} · <code>{preview.path}</code></p><p>{preview.clear ? '只删除这个用户指令文件，不清除项目、其他原生来源或历史上下文。' : `完整替换为「${preview.snapshot?.name}」，覆盖所有本地修改，不回传、不合并。`}</p>
   {!preview.clear ? <pre className="skill-file-list">{preview.snapshot?.content === '' ? '（空文件，不删除）' : preview.snapshot?.content}</pre> : null}<p className="muted">{preview.warning}</p>
   {preview.reload ? <p>将中断并重载 {preview.agent} 的未归档顶层会话，不自动续跑。</p> : null}
   <div className="dialog-actions">
    <button className="btn" disabled={busy} onClick={() => setPreview(null)}>取消</button>
    <button className="btn btn-danger" disabled={busy} onClick={async () => { setBusy(true); setError(null); setUncertain(false); try { await readJson(await authedFetch(`/v1/containers/${id}/instructions`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent: preview.agent, configId: preview.configId, clear: preview.clear, reload: preview.reload, confirmation: preview.confirmation }) })); } catch (err) { setError(err); setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500)); } finally { setBusy(false); setPreview(null); await state.refetch(); } }}>确认{preview.clear ? '清除' : '覆盖'}并重载</button>
   </div>
  </div></Dialog> : null}
 </section>;
}

export function InitialInstructions({ agents, value, onChange }: { agents: string[]; value: Schemas['CreateContainerRequest']['instructions']; onChange: (value: NonNullable<Schemas['CreateContainerRequest']['instructions']>) => void }) {
 const profiles = useQuery({ queryKey: ['instructions'], queryFn: listInstructions });
 const [selected, setSelected] = useState('');
 const [error, setError] = useState<unknown>(null);
 const [preview, setPreview] = useState<Schemas['InstructionPreview'] | null>(null);
 const available = profiles.data?.items.filter((p) => agents.includes(p.agent)) ?? [];
 return <div className="form-field"><span>首次用户指令</span><SelectMenu ariaLabel="首次用户指令配置" value={selected} placeholder="不注入" searchable searchPlaceholder="搜索名称或 ID" options={[{ value: '', label: '不注入' }, ...available.map((p) => ({ value: p.id, label: `${p.name} · ${p.agent}`, note: p.id }))]} onChange={(id) => { setSelected(id); setPreview(null); }} />
  <div className="row">
   <button type="button" className="btn btn-small" disabled={!selected} onClick={async () => { setError(null); try { setPreview(await readJson<Schemas['InstructionPreview']>(await authedFetch(`/v1/instructions/${selected}/preview`, { method: 'POST' }))); } catch (err) { setError(err); } }}>预览首次内容</button>
  </div>
  <ErrorBanner error={error ?? profiles.error} />
  {value?.map((selection) => <div key={selection.configId} className="row"><span>{profiles.data?.items.find((p) => p.id === selection.configId)?.name ?? selection.configId} · 已确认首次覆盖</span><button type="button" className="btn btn-small" onClick={() => onChange(value.filter((v) => v.configId !== selection.configId))}>取消选择</button></div>)}
  {preview ? <Dialog title="确认首次用户指令" onDismiss={() => setPreview(null)}><div className="stack"><p>{preview.snapshot?.name} · {preview.agent} · <code>{preview.path}</code></p><pre>{preview.snapshot?.content === '' ? '（空文件，不删除）' : preview.snapshot?.content}</pre><p>仅首次完整覆盖，不主动 Reload；受理固定内容，资源重试与恢复不重铺最新配置。原生采用须另行核实。</p><button type="button" className="btn btn-primary" disabled={!agents.includes(preview.agent)} onClick={() => { const other = (value ?? []).filter((v) => profiles.data?.items.find((p) => p.id === v.configId)?.agent !== preview.agent); onChange([...other, { configId: preview.configId ?? '', confirmation: preview.confirmation }]); setPreview(null); }}>确认首次覆盖</button></div></Dialog> : null}
 </div>;
}
