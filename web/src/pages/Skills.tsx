import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { authedFetch, expectNoContent, readJson } from '../api/client';
import { listAllContainers, listSkillTemplates } from '../api/endpoints';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu } from '../ui';
import { SkillsPanel } from './SkillsPanel';
import './config-pages.css';
import './skills.css';

type Skill = Schemas['Skill'];
type Template = Schemas['SkillTemplate'];
type ImportRequest = Schemas['SkillImportRequest'];
type Candidate = Schemas['SkillImportPreview']['candidates'][number];
type Pick = NonNullable<ImportRequest['selections']>[number];

export default function Skills() {
  const client = useQueryClient();
  const skills = useQuery({ queryKey: ['skills'], queryFn: async () => readJson<Schemas['SkillList']>(await authedFetch('/v1/skills')) });
  const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates });
  const [tab, setTab] = useState<'templates' | 'content'>('templates');
  const [keyword, setKeyword] = useState('');
  const [importing, setImporting] = useState(false);
  const [editing, setEditing] = useState<Template | 'new' | null>(null);
  const [injecting, setInjecting] = useState<Template | null>(null);
  const [detail, setDetail] = useState<{ skill: Skill; files: Schemas['SkillFile'][] } | null>(null);
  const [renaming, setRenaming] = useState<Skill | null>(null);
  const [name, setName] = useState('');
  const [deleting, setDeleting] = useState<{ kind: 'skills' | 'skill-templates'; id: string; name: string } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const allSkills = skills.data?.items ?? [];
  const needle = keyword.trim().toLowerCase();
  const visibleTemplates = (templates.data?.items ?? []).filter((item) => item.name.toLowerCase().includes(needle));
  const visibleSkills = allSkills.filter((item) => `${item.name} ${item.directory}`.toLowerCase().includes(needle));
  function refresh() { void client.invalidateQueries({ queryKey: ['skills'] }); void client.invalidateQueries({ queryKey: ['skill-templates'] }); }
  async function mutate(action: () => Promise<void>) {
    setBusy(true); setError(null);
    try { await action(); refresh(); } catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <div className="page">
    <div className="page-head">
      <h1>Skill</h1>
      <button className="btn btn-primary" onClick={() => tab === 'templates' ? setEditing('new') : setImporting(true)}>
        <Icon name={tab === 'templates' ? 'plus' : 'upload'} />{tab === 'templates' ? '新建模板' : '导入 Skill'}
      </button>
    </div>
    <nav className="config-tabs" aria-label="Skill">
      {([['templates', 'Skill Template'], ['content', 'Skill 列表']] as const).map(([key, label]) =>
        <button key={key} className={`config-tab${tab === key ? ' active' : ''}`} aria-current={tab === key ? 'page' : undefined} onClick={() => { setTab(key); setKeyword(''); }}>{label}</button>)}
    </nav>
    <div className="toolbar">
      <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 Skill" placeholder={tab === 'templates' ? '搜索模板' : '搜索名称或目录'} value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
      <button className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新 Skill" title="刷新" onClick={() => { void skills.refetch(); void templates.refetch(); }} disabled={skills.isFetching || templates.isFetching}><Icon name="refresh" className={skills.isFetching || templates.isFetching ? 'spin' : undefined} /></button>
    </div>
    <ErrorBanner error={error ?? skills.error ?? templates.error} />
    {skills.isPending || templates.isPending ? <Loading /> : tab === 'templates' ? (
      visibleTemplates.length ? <div className="table-scroll"><table className="table"><thead><tr><th>模板</th><th>Skill</th><th>操作</th></tr></thead><tbody>
        {visibleTemplates.map((template) => <tr key={template.id}>
          <td><button className="config-name" onClick={() => setEditing(template)}><span className="resource-name">{template.name}</span><span className="resource-meta">{template.members.length} 个 Skill</span></button></td>
          <td><div className="skill-members">{template.members.map((id) => <span className="badge" key={id}>{allSkills.find((skill) => skill.id === id)?.name ?? id}</span>)}{!template.members.length ? <span className="muted">—</span> : null}</div></td>
          <td><div className="skill-actions"><button className="btn btn-small" onClick={() => setInjecting(template)}><Icon name="upload" size={14} />注入</button><button className="btn btn-ghost btn-icon-only" aria-label={`编辑 ${template.name}`} title="编辑" onClick={() => setEditing(template)}><Icon name="edit" size={15} /></button><button className="btn btn-ghost btn-icon-only config-danger" aria-label={`删除 ${template.name}`} title="删除" onClick={() => setDeleting({ kind: 'skill-templates', id: template.id, name: template.name })}><Icon name="trash" size={15} /></button></div></td>
        </tr>)}
      </tbody></table></div> : <EmptyState icon="package"><strong>{needle ? '没有匹配的模板' : '暂无模板'}</strong></EmptyState>
    ) : visibleSkills.length ? <div className="table-scroll"><table className="table"><thead><tr><th>名称</th><th>安装目录</th><th>来源</th><th>操作</th></tr></thead><tbody>
      {visibleSkills.map((skill) => <tr key={skill.id}>
        <td><button className="config-name" disabled={busy} onClick={() => void mutate(async () => { setDetail(await readJson(await authedFetch(`/v1/skills/${encodeURIComponent(skill.id)}`))); })}><span className="resource-name">{skill.name}</span></button></td>
        <td><code>{skill.directory}</code></td><td>{skill.source.repository ?? '本地导入'}</td>
        <td><div className="skill-actions"><button className="btn btn-ghost btn-small" onClick={() => { setRenaming(skill); setName(skill.name); }}>重命名</button><button className="btn btn-ghost btn-icon-only config-danger" aria-label={`删除 ${skill.name}`} title="删除" onClick={() => setDeleting({ kind: 'skills', id: skill.id, name: skill.name })}><Icon name="trash" size={15} /></button></div></td>
      </tr>)}
    </tbody></table></div> : <EmptyState icon="package"><strong>{needle ? '没有匹配的 Skill' : '暂无 Skill'}</strong></EmptyState>}
    {importing ? <ImportDialog skills={allSkills} onClose={() => setImporting(false)} onSaved={() => { refresh(); setImporting(false); }} /> : null}
    {editing ? <TemplateDialog template={editing} skills={allSkills} onClose={() => setEditing(null)} onSaved={() => { refresh(); setEditing(null); }} /> : null}
    {injecting ? <InjectDialog template={injecting} onClose={() => setInjecting(null)} /> : null}
    {detail ? <Dialog title={detail.skill.name} onDismiss={() => setDetail(null)}><div className="stack"><p className="muted">{detail.skill.directory} · {detail.files.length} 个文件</p><ul className="skill-file-list">{detail.files.map((file) => <li key={file.path}><code>{file.path}</code><span className="muted">{Math.floor(file.data.length * 3 / 4) - (file.data.endsWith('==') ? 2 : file.data.endsWith('=') ? 1 : 0)} B</span></li>)}</ul></div></Dialog> : null}
    {renaming ? <Dialog title="重命名 Skill" onDismiss={() => setRenaming(null)} dismissDisabled={busy}><div className="stack"><label className="form-field">名称<input value={name} onChange={(event) => setName(event.target.value)} /></label><ErrorBanner error={error} /><button className="btn btn-primary" disabled={busy || !name.trim()} onClick={() => void mutate(async () => { await expectNoContent(await authedFetch(`/v1/skills/${renaming.id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, revision: renaming.revision }) })); setRenaming(null); })}>保存</button></div></Dialog> : null}
    {deleting ? <Dialog title={`删除${deleting.kind === 'skills' ? ' Skill' : '模板'}`} onDismiss={() => setDeleting(null)} dismissDisabled={busy}><div className="stack"><p>确定删除「{deleting.name}」？</p><ErrorBanner error={error} /><div className="skill-actions"><button className="btn" onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={() => void mutate(async () => { await expectNoContent(await authedFetch(`/v1/${deleting.kind}/${deleting.id}`, { method: 'DELETE' })); setDeleting(null); })}>删除</button></div></div></Dialog> : null}
  </div>;
}

function TemplateDialog({ template, skills, onClose, onSaved }: { template: Template | 'new'; skills: Skill[]; onClose: () => void; onSaved: () => void }) {
  const [name, setName] = useState(template === 'new' ? '' : template.name);
  const [members, setMembers] = useState<string[]>(template === 'new' ? [] : template.members);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  return <Dialog title={template === 'new' ? '新建模板' : '编辑模板'} onDismiss={onClose} dismissDisabled={busy}>
    <div className="stack">
      <label className="form-field">名称<input value={name} onChange={(event) => setName(event.target.value)} /></label>
      <div className="section-head"><h3>Skill</h3><span className="muted">已选 {members.length} 项</span></div>
      <div className="skill-selection-list">{skills.map((skill) => <label key={skill.id}><input type="checkbox" checked={members.includes(skill.id)} onChange={(event) => setMembers(event.target.checked ? [...members, skill.id] : members.filter((id) => id !== skill.id))} /><span><span className="resource-name">{skill.name}</span><span className="resource-id">{skill.directory}</span></span></label>)}{!skills.length ? <p className="muted">暂无 Skill</p> : null}</div>
      <ErrorBanner error={error} />
      <div className="skill-actions"><button className="btn" disabled={busy} onClick={onClose}>取消</button><button className="btn btn-primary" disabled={busy || !name.trim()} onClick={async () => {
        setBusy(true); setError(null);
        try { await readJson(await authedFetch(template === 'new' ? '/v1/skill-templates' : `/v1/skill-templates/${template.id}`, { method: template === 'new' ? 'POST' : 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, members, revision: template === 'new' ? 0 : template.revision }) })); onSaved(); } catch (err) { setError(err); } finally { setBusy(false); }
      }}>保存</button></div>
    </div>
  </Dialog>;
}

function InjectDialog({ template, onClose }: { template: Template; onClose: () => void }) {
  const [selected, setSelected] = useState('');
  const environments = useQuery({ queryKey: ['containers', 'skill-injection-targets'], queryFn: listAllContainers });
  const running = (environments.data ?? []).filter((item) => item.status === 'running');
  return <Dialog title={`注入模板 · ${template.name}`} onDismiss={onClose} wide><div className="stack">
    <label className="form-field"><span>目标环境</span><SelectMenu ariaLabel="选择目标环境" value={selected} onChange={setSelected} placeholder="选择环境" searchable options={running.map((item) => ({ value: item.id, label: item.name, triggerLabel: item.name, searchText: `${item.name} ${item.id}` }))} /></label>
    <ErrorBanner error={environments.error} />
    {environments.isPending ? <Loading /> : environments.isSuccess && !running.length ? <p className="muted">暂无运行中的环境</p> : null}
    {selected ? <SkillsPanel key={selected} id={selected} running={true} lockedTemplate={template} /> : null}
  </div></Dialog>;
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
 return <Dialog title="导入 Skill" onDismiss={onClose} dismissDisabled={busy}><div className="stack">
  <select aria-label="导入来源" value={mode} disabled={busy} onChange={(event) => { const value = event.target.value; if (value === 'folder' || value === 'archive' || value === 'github') { setMode(value); setFiles([]); setIdentified(null); setPicks({}); } }}><option value="folder">本地文件夹</option><option value="archive">ZIP / tar.gz / tgz</option><option value="github">公共 GitHub 仓库</option></select>
  {mode === 'github' ? <><label className="form-field">仓库<input value={repository} onChange={(event) => { setRepository(event.target.value); setIdentified(null); }} placeholder="owner/repository" /></label><label className="form-field">分支 / tag / commit<input value={ref} onChange={(event) => { setRef(event.target.value); setIdentified(null); }} /></label></> : <input key={mode} aria-label="选择导入内容" type="file" multiple={mode === 'folder'} accept={mode === 'archive' ? '.zip,.tgz,.tar.gz' : undefined} ref={(input) => { if (input && mode === 'folder') input.setAttribute('webkitdirectory', ''); }} onChange={(event) => { setFiles(Array.from(event.target.files ?? [])); setIdentified(null); setPicks({}); }} />}
  <button className="btn" disabled={busy} onClick={() => void identify()}>识别 Skill</button>
  {identified ? <><h3>识别结果 · {identified.candidates.length}</h3>{identified.candidates.map((candidate) => {
   const pick = picks[candidate.path];
   return <section className="card" key={candidate.path}><label><input type="checkbox" checked={!!pick} onChange={(event) => setPicks((old) => {
    const next = { ...old }; if (event.target.checked) next[candidate.path] = { path: candidate.path, digest: candidate.digest, name: candidate.name, directory: candidate.name.toLowerCase().replace(/[^a-z0-9._-]/g, '-') }; else delete next[candidate.path]; return next;
   })} />{candidate.path} · {candidate.files} 文件 / {candidate.bytes} bytes</label>
   {pick ? <><select aria-label={`更新目标 ${candidate.path}`} value={pick.id ?? ''} onChange={(event) => { const existing = skills.find((skill) => skill.id === event.target.value); changePick(candidate.path, existing ? { id: existing.id, revision: existing.revision, name: existing.name, directory: existing.directory } : { id: undefined, revision: undefined }); }}><option value="">新建 Skill</option>{skills.map((skill) => <option key={skill.id} value={skill.id}>更新 {skill.name} · {skill.id}</option>)}</select><label className="form-field">名称<input value={pick.name} onChange={(event) => changePick(candidate.path, { name: event.target.value })} /></label><label className="form-field">安装目录<input value={pick.directory} disabled={!!pick.id} onChange={(event) => changePick(candidate.path, { directory: event.target.value })} /></label></> : null}</section>;
  })}<button className="btn btn-primary" disabled={busy || !Object.keys(picks).length} onClick={async () => {
   setBusy(true); setError(null);
   try { await readJson(await authedFetch('/v1/skill-imports/import', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ...identified.request, selections: Object.values(picks) }) })); onSaved(); } catch (err) { setError(err); } finally { setBusy(false); }
  }}>导入所选 Skill</button></> : null}
  <ErrorBanner error={error} />
 </div></Dialog>;
}
