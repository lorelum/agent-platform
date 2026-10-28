import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { authedFetch, expectNoContent, readJson } from '../api/client';
import { listSkillTemplates } from '../api/endpoints';
import { Dialog, ErrorBanner, InfoBanner, Loading } from '../ui';

type Skill = Schemas['Skill'];
type Template = Schemas['SkillTemplate'];
type ImportRequest = Schemas['SkillImportRequest'];
type Candidate = Schemas['SkillImportPreview']['candidates'][number];
type Pick = NonNullable<ImportRequest['selections']>[number];
export default function Skills() {
 const client = useQueryClient();
 const skills = useQuery({ queryKey: ['skills'], queryFn: async () => readJson<Schemas['SkillList']>(await authedFetch('/v1/skills')) });
 const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates });
 const [tab, setTab] = useState<'content' | 'templates'>('content');
 const [importing, setImporting] = useState(false);
 const [editing, setEditing] = useState<Template | 'new' | null>(null);
 const [detail, setDetail] = useState<{ skill: Skill; files: Schemas['SkillFile'][] } | null>(null);
 const [renaming, setRenaming] = useState<Skill | null>(null);
 const [name, setName] = useState('');
 const [deleting, setDeleting] = useState<{ kind: 'skills' | 'skill-templates'; id: string } | null>(null);
 const [error, setError] = useState<unknown>(null);
 const [busy, setBusy] = useState(false);
 function refresh() { void client.invalidateQueries({ queryKey: ['skills'] }); void client.invalidateQueries({ queryKey: ['skill-templates'] }); }
 async function mutate(action: () => Promise<void>) {
  setBusy(true); setError(null);
  try { await action(); refresh(); } catch (err) { setError(err); } finally { setBusy(false); }
 }
 return <div className="page">
  <div className="page-head"><h1>Skills</h1><button className="btn btn-primary" onClick={() => setImporting(true)}>导入完整 Skill</button></div>
  <InfoBanner title="平台当前内容，不是实时绑定">模板或内容保存不会改变已有环境；Pod 修改不回传。注入时固定内容并整目录覆盖。不要导入凭据。</InfoBanner>
  <div className="tabs"><button className="btn" onClick={() => setTab('content')}>内容库</button><button className="btn" onClick={() => setTab('templates')}>组模板</button></div>
  <ErrorBanner error={error ?? skills.error ?? templates.error} />
  {skills.isPending || templates.isPending ? <Loading /> : null}
  {tab === 'content' ? <div className="table-scroll"><table className="table"><thead><tr><th>名称 / 稳定 ID</th><th>安装目录</th><th>来源 / 当前摘要</th><th>操作</th></tr></thead><tbody>
   {skills.data?.items.map((skill) => <tr key={skill.id}><td>{skill.name}<br /><code>{skill.id}</code></td><td>{skill.directory}</td><td>{skill.source.repository ?? '本地上传'}<br />{skill.source.commit}<br /><code>{skill.digest.slice(0, 16)}</code></td><td>
    <button className="btn btn-small" disabled={busy} onClick={() => void mutate(async () => { setDetail(await readJson(await authedFetch(`/v1/skills/${encodeURIComponent(skill.id)}`))); })}>查看完整文件</button>
    <button className="btn btn-small" onClick={() => { setRenaming(skill); setName(skill.name); }}>改显示名</button>
    <button className="btn btn-small" onClick={() => setImporting(true)}>重新导入 / 指定 ID 更新</button>
    <button className="btn btn-small" onClick={() => setDeleting({ kind: 'skills', id: skill.id })}>删除</button>
   </td></tr>)}
  </tbody></table></div> : <section className="card"><button className="btn" onClick={() => setEditing('new')}>新建模板</button><table className="table"><thead><tr><th>模板</th><th>成员</th><th>操作</th></tr></thead><tbody>
   {templates.data?.items.map((template) => <tr key={template.id}><td>{template.name}<br /><code>{template.id}</code></td><td>{template.members.map((id) => skills.data?.items.find((skill) => skill.id === id)?.name ?? id).join('、') || '空模板：下次显式注入清理原责任集合'}</td><td><button className="btn" onClick={() => setEditing(template)}>编辑</button><button className="btn" onClick={() => setDeleting({ kind: 'skill-templates', id: template.id })}>删除</button></td></tr>)}
  </tbody></table></section>}
  {importing ? <ImportDialog skills={skills.data?.items ?? []} onClose={() => setImporting(false)} onSaved={() => { refresh(); setImporting(false); }} /> : null}
  {editing ? <TemplateDialog template={editing} skills={skills.data?.items ?? []} onClose={() => setEditing(null)} onSaved={() => { refresh(); setEditing(null); }} /> : null}
  {detail ? <Dialog title={detail.skill.name} onDismiss={() => setDetail(null)}><p>完整保留 {detail.files.length} 个文件；安装目录 {detail.skill.directory}。</p><ul>{detail.files.map((file) => <li key={file.path}><code>{file.path}</code> · mode {file.mode.toString(8)} · {file.data.length * 3 / 4 - (file.data.endsWith('==') ? 2 : file.data.endsWith('=') ? 1 : 0)} bytes</li>)}</ul><button className="btn" onClick={() => setDetail(null)}>关闭</button></Dialog> : null}
  {renaming ? <Dialog title="修改显示名（安装目录不变）" onDismiss={() => setRenaming(null)}><input aria-label="显示名" value={name} onChange={(event) => setName(event.target.value)} /><button className="btn" disabled={busy} onClick={() => void mutate(async () => { await expectNoContent(await authedFetch(`/v1/skills/${renaming.id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, revision: renaming.revision }) })); setRenaming(null); })}>保存</button></Dialog> : null}
  {deleting ? <Dialog title="确认删除平台登记" onDismiss={() => setDeleting(null)}><p>不会删除 worker 文件或改变已受理内容。内容被模板引用时拒绝删除。</p><button className="btn btn-danger" disabled={busy} onClick={() => void mutate(async () => { await expectNoContent(await authedFetch(`/v1/${deleting.kind}/${deleting.id}`, { method: 'DELETE' })); setDeleting(null); })}>确认删除</button></Dialog> : null}
 </div>;
}
function TemplateDialog({ template, skills, onClose, onSaved }: { template: Template | 'new'; skills: Skill[]; onClose: () => void; onSaved: () => void }) {
 const [name, setName] = useState(template === 'new' ? '' : template.name);
 const [members, setMembers] = useState<string[]>(template === 'new' ? [] : template.members);
 const [error, setError] = useState<unknown>(null);
 const [busy, setBusy] = useState(false);
 return <Dialog title="组模板" onDismiss={onClose} dismissDisabled={busy}>
  <label className="form-field">名称<input value={name} onChange={(event) => setName(event.target.value)} /></label>
  <p>成员只引用平台当前内容；同一模板不能含重复安装目录。空模板可清理原托管目录。</p>
  {skills.map((skill) => <label className="form-field" key={skill.id}><span><input type="checkbox" checked={members.includes(skill.id)} onChange={(event) => setMembers(event.target.checked ? [...members, skill.id] : members.filter((id) => id !== skill.id))} />{skill.name} · {skill.directory} · {skill.id}</span></label>)}
  <ErrorBanner error={error} /><button className="btn btn-primary" disabled={busy || !name.trim()} onClick={async () => {
   setBusy(true); setError(null);
   try { await readJson(await authedFetch(template === 'new' ? '/v1/skill-templates' : `/v1/skill-templates/${template.id}`, { method: template === 'new' ? 'POST' : 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, members, revision: template === 'new' ? 0 : template.revision }) })); onSaved(); } catch (err) { setError(err); } finally { setBusy(false); }
  }}>保存，不下发</button>
 </Dialog>;
}
function ImportDialog({ skills, onClose, onSaved }: { skills: Skill[]; onClose: () => void; onSaved: () => void }) {
 const [mode, setMode] = useState<'folder' | 'archive' | 'github'>('folder');
 const [files, setFiles] = useState<File[]>([]);
 const [repository, setRepository] = useState('');
 const [ref, setRef] = useState('');
 const [identified, setIdentified] = useState<{ request: ImportRequest; candidates: Candidate[] } | null>(null);
 const [picks, setPicks] = useState<Record<string, Pick>>({});
 const [error, setError] = useState<unknown>(null);
 const [busy, setBusy] = useState(false);
 function changePick(path: string, patch: Partial<Pick>) { setPicks((old) => { const pick = old[path]; return pick ? { ...old, [path]: { ...pick, ...patch } } : old; }); }
 async function identify() {
  setBusy(true); setError(null); setIdentified(null); setPicks({});
  try {
   const request: ImportRequest = {};
   if (mode === 'github') { request.repository = repository; request.ref = ref; }
   else {
    if (!files.length || files.reduce((total, file) => total + file.size, 0) > 16 * 1024 * 1024) throw new Error('请选择文件；上传原始总量最多 16 MiB。');
    const encoded = await Promise.all(files.map(async (file): Promise<Schemas['SkillFile']> => {
     const bytes = new Uint8Array(await file.arrayBuffer()); let binary = '';
     for (let start = 0; start < bytes.length; start += 8192) binary += String.fromCharCode(...bytes.subarray(start, start + 8192));
     return { path: file.webkitRelativePath || file.name, mode: 420, data: btoa(binary) };
    }));
    if (mode === 'archive') { request.archive = encoded[0]!.data; request.format = files[0]!.name.toLowerCase().endsWith('.zip') ? 'zip' : 'tgz'; }
    else request.files = encoded;
   }
   const preview = await readJson<Schemas['SkillImportPreview']>(await authedFetch('/v1/skill-imports/preview', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(request) }));
   if (mode === 'github') { request.repository = preview.source.repository; request.ref = preview.source.commit; }
   setIdentified({ request, candidates: preview.candidates });
  } catch (err) { setError(err); } finally { setBusy(false); }
 }
 return <Dialog title="识别并导入完整 Skills" onDismiss={onClose} dismissDisabled={busy}>
  <p>ZIP/tgz、主动选择的文件夹或公共 GitHub。保留完整 references/scripts/assets，不执行脚本、不安装依赖、不读取服务器路径。</p>
  <p>归档16 MiB；展开32 MiB/4096条目；单文件2 MiB。注入合包压缩640 KiB、解压JSON 8 MiB/1024文件；越限拒绝，不截断。文件夹上传的执行位不可读取，保存为0644；归档保留普通执行位。</p>
  <select aria-label="导入来源" value={mode} disabled={busy} onChange={(event) => { const value = event.target.value; if (value === 'folder' || value === 'archive' || value === 'github') { setMode(value); setFiles([]); setIdentified(null); setPicks({}); } }}><option value="folder">本地文件夹</option><option value="archive">ZIP / tar.gz / tgz</option><option value="github">公共 GitHub 仓库</option></select>
  {mode === 'github' ? <><label className="form-field">仓库<input value={repository} onChange={(event) => { setRepository(event.target.value); setIdentified(null); }} placeholder="owner/repository" /></label><label className="form-field">分支 / tag / commit<input value={ref} onChange={(event) => { setRef(event.target.value); setIdentified(null); }} /></label></> : <input key={mode} aria-label="选择导入内容" type="file" multiple={mode === 'folder'} accept={mode === 'archive' ? '.zip,.tgz,.tar.gz' : undefined} ref={(input) => { if (input && mode === 'folder') input.setAttribute('webkitdirectory', ''); }} onChange={(event) => { setFiles(Array.from(event.target.files ?? [])); setIdentified(null); setPicks({}); }} />}
  <button className="btn" disabled={busy} onClick={() => void identify()}>识别 SKILL.md</button>
  {identified ? <><p>识别 {identified.candidates.length} 个；勾选并明确新建或更新原 ID。同名不会自动合并。</p>{identified.candidates.map((candidate) => {
   const pick = picks[candidate.path];
   return <section className="card" key={candidate.path}><label><input type="checkbox" checked={!!pick} onChange={(event) => setPicks((old) => {
    const next = { ...old }; if (event.target.checked) next[candidate.path] = { path: candidate.path, digest: candidate.digest, name: candidate.name, directory: candidate.name.toLowerCase().replace(/[^a-z0-9._-]/g, '-') }; else delete next[candidate.path]; return next;
   })} />{candidate.path} · {candidate.files} 文件 / {candidate.bytes} bytes</label>
   {pick ? <><select aria-label={`更新目标 ${candidate.path}`} value={pick.id ?? ''} onChange={(event) => { const existing = skills.find((skill) => skill.id === event.target.value); changePick(candidate.path, existing ? { id: existing.id, revision: existing.revision, name: existing.name, directory: existing.directory } : { id: undefined, revision: undefined }); }}><option value="">新建独立 ID</option>{skills.map((skill) => <option key={skill.id} value={skill.id}>更新 {skill.name} · {skill.id}</option>)}</select><label className="form-field">显示名<input value={pick.name} onChange={(event) => changePick(candidate.path, { name: event.target.value })} /></label><label className="form-field">安装目录（创建后不变）<input value={pick.directory} disabled={!!pick.id} onChange={(event) => changePick(candidate.path, { directory: event.target.value })} /></label></> : null}</section>;
  })}<button className="btn btn-primary" disabled={busy || !Object.keys(picks).length} onClick={async () => {
   setBusy(true); setError(null);
   try { await readJson(await authedFetch('/v1/skill-imports/import', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ...identified.request, selections: Object.values(picks) }) })); onSaved(); } catch (err) { setError(err); } finally { setBusy(false); }
  }}>导入选中完整内容，不下发</button></> : null}
  <ErrorBanner error={error} />
 </Dialog>;
}
