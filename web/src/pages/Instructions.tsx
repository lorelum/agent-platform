import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { authedFetch, readJson } from '../api/client';
import { Dialog, ErrorBanner, Loading, SelectMenu } from '../ui';

export default function Instructions() {
 const query = useQuery({ queryKey: ['instructions'], queryFn: async () => readJson<{ items: Schemas['Instruction'][] }>(await authedFetch('/v1/instructions')) });
 const [editing, setEditing] = useState<Schemas['InstructionWrite'] & { id?: string } | null>(null);
 const [deleting, setDeleting] = useState<Schemas['Instruction'] | null>(null);
 const [busy, setBusy] = useState(false);
 const [error, setError] = useState<unknown>(null);
 return <div className="page stack"><div className="page-head"><h2>用户指令</h2><button className="btn btn-primary" onClick={() => { setError(null); setEditing({ name: '', agent: 'codex', content: '', revision: 0 }); }}>新建配置</button></div>
  <p className="muted">多份命名配置共用一个列表；标签限定适用 Agent，实际文件名始终为 AGENTS.md。保存、删除不会修改环境。</p>
  <ErrorBanner error={error ?? query.error} />{query.isPending ? <Loading /> : null}
  <div className="card table-scroll"><table className="table"><thead><tr><th>名称</th><th>Agent</th><th>原生文件名</th><th>操作</th></tr></thead><tbody>{query.data?.items.map((item) => <tr key={item.id}><td>{item.name}</td><td><span className="badge">{item.agent === 'omp' ? 'OMP' : 'Codex'}</span></td><td><code>AGENTS.md</code></td><td><button className="btn btn-small" onClick={() => { setError(null); setEditing(item); }}>编辑</button><button className="btn btn-small" onClick={() => setDeleting(item)}>删除</button></td></tr>)}</tbody></table></div>
  {query.data?.items.length === 0 ? <p className="muted">暂无配置；新建或在环境中显式应用。</p> : null}
  {editing ? <Dialog title={editing.id ? '编辑用户指令' : '新建用户指令'} onDismiss={() => setEditing(null)} dismissDisabled={busy}><div className="stack">
   <label className="form-field"><span>平台显示名</span><input maxLength={256} value={editing.name} onChange={(e) => setEditing({ ...editing, name: e.target.value })} /></label>
   <div className="form-field"><span>适用 Agent</span><SelectMenu ariaLabel="适用 Agent" value={editing.agent} options={[{ value: 'codex', label: 'Codex' }, { value: 'omp', label: 'OMP' }]} onChange={(agent) => { if (agent === 'codex' || agent === 'omp') setEditing({ ...editing, agent }); }} /></div>
   <label className="form-field"><span>AGENTS.md 内容（UTF-8 最多 64 KiB）</span><textarea aria-label="AGENTS.md 内容" rows={16} value={editing.content} onChange={(e) => setEditing({ ...editing, content: e.target.value })} /></label>
   <p className="muted">空文本保存为空文件；不会自动清除。内容不做继承、变量替换或拼接。</p><ErrorBanner error={error} />
   <button className="btn btn-primary" disabled={busy || !editing.name.trim()} onClick={async () => { setBusy(true); setError(null); try { await readJson(await authedFetch(editing.id ? `/v1/instructions/${editing.id}` : '/v1/instructions', { method: editing.id ? 'PUT' : 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name: editing.name, agent: editing.agent, content: editing.content, revision: editing.revision }) })); setEditing(null); await query.refetch(); } catch (err) { setError(err); } finally { setBusy(false); } }}>保存到平台</button>
  </div></Dialog> : null}
  {deleting ? <Dialog title="删除平台配置" onDismiss={() => setDeleting(null)} dismissDisabled={busy}><div className="stack"><p>删除「{deleting.name}」？已接受内容和环境文件不受影响。</p><ErrorBanner error={error} /><button className="btn btn-danger" disabled={busy} onClick={async () => { setBusy(true); setError(null); try { const response = await authedFetch(`/v1/instructions/${deleting.id}`, { method: 'DELETE' }); if (!response.ok) await readJson(response); setDeleting(null); await query.refetch(); } catch (err) { setError(err); } finally { setBusy(false); } }}>确认删除</button></div></Dialog> : null}
 </div>;
}
