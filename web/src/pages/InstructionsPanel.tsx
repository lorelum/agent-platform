import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { ApiError, authedFetch, readJson } from '../api/client';
import { Dialog, ErrorBanner, SelectMenu } from '../ui';
import { NativeResults } from './SkillsPanel';

type Agent = 'codex' | 'omp';
export function InstructionsPanel({ id, running, agents }: { id: string; running: boolean; agents: string[] }) {
 const profiles = useQuery({ queryKey: ['instructions'], queryFn: async () => readJson<{ items: Schemas['Instruction'][] }>(await authedFetch('/v1/instructions')) });
 const state = useQuery({ queryKey: ['worker-instructions', id], queryFn: async () => readJson<{ items: Schemas['WorkerInstruction'][] }>(await authedFetch(`/v1/containers/${id}/instructions`)), refetchInterval: (query) => query.state.data?.items.some((s) => ['accepted', 'dispatched'].includes(s.operation.status)) ? 2000 : false });
 const [selected, setSelected] = useState('');
 const [reload, setReload] = useState(false);
 const [preview, setPreview] = useState<Schemas['InstructionPreview'] | null>(null);
 const [busy, setBusy] = useState(false);
 const [error, setError] = useState<unknown>(null);
 const [uncertain, setUncertain] = useState(false);
 async function prepare(agent: Agent, clear: boolean, configId?: string) {
  setBusy(true); setError(null);
  try { setPreview(await readJson<Schemas['InstructionPreview']>(await authedFetch(`/v1/containers/${id}/instructions/preview`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent, configId, clear, reload }) }))); }
  catch (err) { setError(err); } finally { setBusy(false); }
 }
 const available = profiles.data?.items.filter((p) => agents.includes(p.agent)) ?? [];
 const choice = available.find((p) => p.id === selected);
 return <section className="card stack"><div className="section-head"><h3>用户指令</h3><button className="btn btn-small" onClick={() => void state.refetch()}>刷新结果</button></div>
  <p className="muted">显式完整覆盖目标用户 AGENTS.md，包括本地修改；不改项目指令或其他来源。资源就绪不代表装配或采用成功。</p>
  <SelectMenu ariaLabel="用户指令配置" value={selected} onChange={setSelected} placeholder="选择命名配置" options={available.map((p) => ({ value: p.id, label: `${p.name} · ${p.agent === 'omp' ? 'OMP' : 'Codex'}` }))} />
  <label><input type="checkbox" checked={reload} onChange={(e) => setReload(e.target.checked)} />应用并重载对应 Agent 的未归档顶层会话</label>
  <div className="row"><button className="btn btn-primary" disabled={!running || !choice || busy} onClick={() => { if (choice) void prepare(choice.agent, false, choice.id); }}>预览覆盖</button>
   {(['codex', 'omp'] as const).filter((a) => agents.includes(a)).map((agent) => <button key={agent} className="btn" disabled={!running || busy} onClick={() => void prepare(agent, true)}>显式清除 {agent} 用户文件</button>)}
  </div><ErrorBanner error={error ?? profiles.error ?? state.error} />{uncertain ? <p role="status">受理结果未知；不会自动重发。刷新结果并重新确认后再显式操作。</p> : null}
  {state.data?.items.map(({ agent, initial, operation }) => <details key={agent} open className="skill-results"><summary>{agent} · {initial ? '首次配置' : '最近应用'} · {operation.status}</summary><p>文件：{operation.file}；原生采用：{operation.adoption}（未确认）</p>{operation.reason ? <p>{operation.reason}</p> : null}{operation.reload ? <NativeResults value={operation.native ? { [agent]: operation.native } : null} /> : <p className="muted">未主动 Reload</p>}</details>)}
  {preview ? <Dialog title={preview.clear ? '确认清除用户指令' : '确认覆盖用户指令'} onDismiss={() => setPreview(null)} dismissDisabled={busy}><div className="stack">
   <p>目标：{preview.agent} · <code>{preview.path}</code></p><p>{preview.clear ? '只删除这个用户指令文件，不清除项目、其他原生来源或历史上下文。' : `完整替换为「${preview.snapshot?.name}」，覆盖所有本地修改，不回传、不合并。`}</p>
   {!preview.clear ? <pre className="skill-file-list">{preview.snapshot?.content === '' ? '（空文件，不删除）' : preview.snapshot?.content}</pre> : null}<p className="muted">{preview.warning}</p>
   {preview.reload ? <p>同时中断该 Agent 全部未归档顶层会话并 Reload；排除 internal/background/子会话，不重启共享 Paseo/Pod、不续跑。零 turn 会话可能失败；回执不证明采用。</p> : <p>仅应用，不主动 Reload；新会话仍按原生发现规则读取。</p>}
   <button className="btn btn-danger" disabled={busy} onClick={async () => { setBusy(true); setError(null); setUncertain(false); try { await readJson(await authedFetch(`/v1/containers/${id}/instructions`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agent: preview.agent, configId: preview.configId, clear: preview.clear, reload: preview.reload, confirmation: preview.confirmation }) })); } catch (err) { setError(err); setUncertain(!(err instanceof ApiError && err.status >= 400 && err.status < 500)); } finally { setBusy(false); setPreview(null); await state.refetch(); } }}>确认{preview.clear ? '清除' : '覆盖'}</button>
  </div></Dialog> : null}
 </section>;
}

export function InitialInstructions({ agents, value, onChange }: { agents: string[]; value: Schemas['CreateContainerRequest']['instructions']; onChange: (value: NonNullable<Schemas['CreateContainerRequest']['instructions']>) => void }) {
 const profiles = useQuery({ queryKey: ['instructions'], queryFn: async () => readJson<{ items: Schemas['Instruction'][] }>(await authedFetch('/v1/instructions')) });
 const [selected, setSelected] = useState('');
 const [error, setError] = useState<unknown>(null);
 const [preview, setPreview] = useState<Schemas['InstructionPreview'] | null>(null);
 const available = profiles.data?.items.filter((p) => agents.includes(p.agent)) ?? [];
 return <div className="stack"><h4>首次用户指令（可选，每个已选 Agent 最多一份）</h4><SelectMenu ariaLabel="首次用户指令配置" value={selected} placeholder="不选择则不注入" options={available.map((p) => ({ value: p.id, label: `${p.name} · ${p.agent}` }))} onChange={(id) => { setSelected(id); setPreview(null); }} />
  <button type="button" className="btn btn-small" disabled={!selected} onClick={async () => { setError(null); try { setPreview(await readJson<Schemas['InstructionPreview']>(await authedFetch(`/v1/instructions/${selected}/preview`, { method: 'POST' }))); } catch (err) { setError(err); } }}>预览首次内容</button>
  <ErrorBanner error={error ?? profiles.error} />
  {value?.map((selection) => <div key={selection.configId} className="row"><span>{profiles.data?.items.find((p) => p.id === selection.configId)?.name ?? selection.configId} · 已确认首次覆盖</span><button type="button" className="btn btn-small" onClick={() => onChange(value.filter((v) => v.configId !== selection.configId))}>取消选择</button></div>)}
  {preview ? <Dialog title="确认首次用户指令" onDismiss={() => setPreview(null)}><div className="stack"><p>{preview.snapshot?.name} · {preview.agent} · <code>{preview.path}</code></p><pre>{preview.snapshot?.content === '' ? '（空文件，不删除）' : preview.snapshot?.content}</pre><p>仅首次完整覆盖，不主动 Reload；受理固定内容，资源重试与恢复不重铺最新配置。原生采用须另行核实。</p><button type="button" className="btn btn-primary" disabled={!agents.includes(preview.agent)} onClick={() => { const other = (value ?? []).filter((v) => profiles.data?.items.find((p) => p.id === v.configId)?.agent !== preview.agent); onChange([...other, { configId: preview.configId ?? '', confirmation: preview.confirmation }]); setPreview(null); }}>确认首次覆盖</button></div></Dialog> : null}
 </div>;
}
