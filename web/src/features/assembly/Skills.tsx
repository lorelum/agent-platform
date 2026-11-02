import { useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, expectNoContent, readJson } from '../../api/client';
import { listAllContainers } from '../environments/api';
import { listSkillTemplates } from './skills-api';
import { Dialog, EmptyState, ErrorBanner, Icon, Loading, SelectMenu, useEditorDismiss } from '../../shared/ui';
import { SkillsPanel } from './SkillsPanel';
import { GithubLogo, FolderOpen } from '@phosphor-icons/react';
import { SkillImportDialog } from './SkillImportDialog';
import { SkillIcon, skillTone } from './SkillIcon';
import './config-pages.css';
import './skills.css';

type Skill = Schemas['Skill'];
type Template = Schemas['SkillTemplate'];

export default function Skills() {
  const client = useQueryClient();
  const skills = useQuery({ queryKey: ['skills'], queryFn: async () => readJson<Schemas['SkillList']>(await authedFetch('/v1/skills')) });
  const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates });
  const [params, setParams] = useSearchParams();
  const tab = params.get('tab') === 'content' ? 'content' : 'templates';
  const [keyword, setKeyword] = useState('');
  const [importing, setImporting] = useState(false);
  const [editing, setEditing] = useState<Template | 'new' | null>(null);
  const [injecting, setInjecting] = useState<Template | null>(null);
  const [deleting, setDeleting] = useState<{ kind: 'skills' | 'skill-templates'; id: string; name: string } | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const allSkills = skills.data?.items ?? [];
  const needle = keyword.trim().toLowerCase();
  const visibleTemplates = (templates.data?.items ?? []).filter((item) => item.name.toLowerCase().includes(needle));
  const visibleSkills = allSkills.filter((item) => item.name.toLowerCase().includes(needle));
  const activeQuery = tab === 'templates' ? templates : skills;
  const isEmpty = activeQuery.isSuccess && activeQuery.data.items.length === 0;
  function refresh() { void client.invalidateQueries({ queryKey: ['skill'] }); void client.invalidateQueries({ queryKey: ['skills'] }); void client.invalidateQueries({ queryKey: ['skill-templates'] }); }
  async function mutate(action: () => Promise<void>) {
    setBusy(true); setError(null);
    try { await action(); refresh(); } catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <div className="page">
    <div className="page-head">
      <h1>Skill</h1>
      {!isEmpty ? <button className="btn btn-primary" onClick={() => tab === 'templates' ? setEditing('new') : setImporting(true)}>
        <Icon name={tab === 'templates' ? 'plus' : 'upload'} />{tab === 'templates' ? '新建模板' : '导入 skill'}
      </button> : null}
    </div>
    <nav className="config-tabs" aria-label="Skill">
      {([['templates', 'skill template'], ['content', 'skill 列表']] as const).map(([key, label]) =>
        <button key={key} className={`config-tab${tab === key ? ' active' : ''}`} aria-current={tab === key ? 'page' : undefined} onClick={() => { setParams(key === 'content' ? { tab: 'content' } : {}); setKeyword(''); }}>{label}</button>)}
    </nav>
    <div className="toolbar">
      <label className="search-field"><Icon name="search" size={15} /><input aria-label="搜索 skill" placeholder={tab === 'templates' ? '搜索模板' : '搜索 skill'} value={keyword} onChange={(event) => setKeyword(event.target.value)} /></label>
      <button className="btn btn-ghost btn-icon-only btn-refresh" aria-label="刷新 skill" onClick={() => { void skills.refetch(); void templates.refetch(); }} disabled={skills.isFetching || templates.isFetching}><Icon name="refresh" size={14} className={skills.isFetching || templates.isFetching ? 'spin' : undefined} /></button>
    </div>
    <ErrorBanner error={error ?? skills.error ?? templates.error} />
    {skills.isPending || templates.isPending ? <Loading /> : tab === 'templates' ? (
      visibleTemplates.length ? <div className="table-scroll"><table className="table skill-template-table"><thead><tr><th>模板</th><th>skill</th><th>操作</th></tr></thead><tbody>
        {visibleTemplates.map((template) => <tr key={template.id}>
          <td><button className="config-name" onClick={() => setEditing(template)}><span className="resource-name">{template.name}</span></button></td>
          <td><div className="skill-members">{template.members.slice(0, 4).map((id) => { const name = allSkills.find((skill) => skill.id === id)?.name ?? id; return <span className="badge skill-tag" data-tone={skillTone(name)} key={id}>{name}</span>; })}{!template.members.length ? <span className="muted">—</span> : null}</div></td>
          <td><div className="skill-actions"><button className="btn btn-small" onClick={() => setInjecting(template)}><Icon name="upload" size={14} />注入</button><button className="btn btn-ghost btn-small" aria-label={`编辑 ${template.name}`} onClick={() => setEditing(template)}><Icon name="edit" size={15} />编辑</button><button className="btn btn-ghost btn-small config-danger" aria-label={`删除 ${template.name}`} onClick={() => setDeleting({ kind: 'skill-templates', id: template.id, name: template.name })}><Icon name="trash" size={15} />删除</button></div></td>
        </tr>)}
      </tbody></table></div> : <EmptyState icon={needle ? 'search' : 'skill'}>
        <strong>{needle ? '没有匹配的模板' : '暂无模板'}</strong>
        {isEmpty && !needle ? <p>将 Skill 组合为模板，按需装配到环境。</p> : null}
        {needle ? <button className="btn" onClick={() => setKeyword('')}>清空搜索</button> : isEmpty ? (
          <button className="btn btn-primary" onClick={() => setEditing('new')}><Icon name="plus" />新建模板</button>
        ) : null}
      </EmptyState>
    ) : visibleSkills.length ? <div className="skill-library-grid">
      {visibleSkills.map((skill) => <article className="skill-library-card" key={skill.id}>
        <div className="skill-card-header">
          <Link className="skill-name-button" to={`/skills/${encodeURIComponent(skill.id)}`}><SkillIcon name={skill.name} /><span className="resource-name">{skill.name}</span></Link>
          <div className="skill-actions skill-card-actions"><button className="btn btn-ghost btn-small config-danger" aria-label={`删除 ${skill.name}`} onClick={() => setDeleting({ kind: 'skills', id: skill.id, name: skill.name })}><Icon name="trash" size={15} />删除</button></div>
        </div>
        <div className="skill-source"><span className="skill-source-icon" role="img" aria-label={skill.source.kind === 'github' ? 'GitHub' : '本地'}>{skill.source.kind === 'github' ? <GithubLogo size={17} /> : <FolderOpen size={17} />}</span>{skill.source.kind === 'github' && skill.source.repository ? <a className="skill-source-path" href={skill.source.repository.startsWith('https://github.com/') ? skill.source.repository : `https://github.com/${skill.source.repository}`} target="_blank" rel="noreferrer">{skill.source.repository.replace(/^https:\/\/github.com\//, '')}</a> : <span className="skill-source-path">{skill.source.path ?? '本地目录'}</span>}</div>
      </article>)}
    </div> : <EmptyState icon={needle ? 'search' : 'skill'}>
      <strong>{needle ? '没有匹配的 skill' : '暂无 skill'}</strong>
      {isEmpty && !needle ? <p>导入可复用的 Skill，按需组合为模板。</p> : null}
      {needle ? <button className="btn" onClick={() => setKeyword('')}>清空搜索</button> : isEmpty ? (
        <button className="btn btn-primary" onClick={() => setImporting(true)}><Icon name="upload" />导入 skill</button>
      ) : null}
    </EmptyState>}
    {importing ? <SkillImportDialog skills={allSkills} onClose={() => setImporting(false)} onSaved={refresh} /> : null}
    {editing ? <TemplateDialog template={editing} skills={allSkills} onClose={() => setEditing(null)} onSaved={() => { refresh(); setEditing(null); }} /> : null}
    {injecting ? <InjectDialog template={injecting} onClose={() => setInjecting(null)} /> : null}
    {deleting ? <Dialog title={`删除${deleting.kind === 'skills' ? ' Skill' : '模板'}`} onDismiss={() => setDeleting(null)} dismissDisabled={busy}><div className="stack"><p>确定删除「{deleting.name}」？</p><ErrorBanner error={error} /><div className="skill-actions"><button className="btn" onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={() => void mutate(async () => { await expectNoContent(await authedFetch(`/v1/${deleting.kind}/${deleting.id}`, { method: 'DELETE' })); setDeleting(null); })}>删除</button></div></div></Dialog> : null}
  </div>;
}

function TemplateDialog({ template, skills, onClose, onSaved }: { template: Template | 'new'; skills: Skill[]; onClose: () => void; onSaved: () => void }) {
  const [name, setName] = useState(template === 'new' ? '' : template.name);
  const [members, setMembers] = useState<string[]>(template === 'new' ? [] : template.members);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const originalMembers = template === 'new' ? [] : template.members;
  const allSelected = skills.length > 0 && skills.every((skill) => members.includes(skill.id));
  const dirty = name !== (template === 'new' ? '' : template.name) ||
    members.length !== originalMembers.length || members.some((id, index) => id !== originalMembers[index]);
  const { dismiss, protection } = useEditorDismiss(dirty, busy, onClose);
  return <Dialog title={template === 'new' ? '新建模板' : '编辑模板'} onDismiss={dismiss} dismissDisabled={busy}>
    {protection}
    <fieldset className="form-fields stack skill-template-fields" disabled={busy}>
      <label className="form-field">名称<input value={name} onChange={(event) => setName(event.target.value)} /></label>
      <div className="skill-selection">
      <div className="section-head"><h3>Skill</h3><label className="skill-check skill-select-all"><input type="checkbox" aria-label="全选 Skill" disabled={!skills.length} checked={allSelected} ref={(input) => { if (input) input.indeterminate = members.length > 0 && !allSelected; }} onChange={(event) => setMembers(event.target.checked ? skills.map((skill) => skill.id) : [])} />全选</label></div>
      <div className="skill-selection-list">{skills.map((skill) => <label className="skill-choice" key={skill.id}><SkillIcon name={skill.name} /><span className="skill-choice-copy"><span className="resource-name">{skill.name}</span><span className="resource-meta">{skill.source.repository ?? skill.source.path ?? '本地'}</span></span><input type="checkbox" checked={members.includes(skill.id)} onChange={(event) => setMembers(event.target.checked ? [...members, skill.id] : members.filter((id) => id !== skill.id))} /></label>)}{!skills.length ? <p className="muted">暂无 skill</p> : null}</div>
      <div className="skill-selection-count" aria-live="polite">已选 {members.length} 项</div>
      </div>
      <ErrorBanner error={error} />
      <div className="skill-actions"><button className="btn" disabled={busy} onClick={dismiss}>取消</button><button className="btn btn-primary" disabled={busy || !name.trim()} onClick={async () => {
        setBusy(true); setError(null);
        try { await readJson(await authedFetch(template === 'new' ? '/v1/skill-templates' : `/v1/skill-templates/${template.id}`, { method: template === 'new' ? 'POST' : 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, members, revision: template === 'new' ? 0 : template.revision }) })); onSaved(); } catch (err) { setError(err); } finally { setBusy(false); }
      }}>保存</button></div>
    </fieldset>
  </Dialog>;
}

function InjectDialog({ template, onClose }: { template: Template; onClose: () => void }) {
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const environments = useQuery({ queryKey: ['containers', 'skill-injection-targets'], queryFn: listAllContainers });
  const running = (environments.data ?? []).filter((item) => item.status === 'running');
  const target = running.find((item) => item.id === selected);
  return <Dialog title={`注入模板 · ${template.name}`} onDismiss={onClose} dismissDisabled={busy} wide className="skill-inject-dialog"><div className="stack">
    <label className="form-field"><span>目标环境</span><SelectMenu ariaLabel="选择目标环境" value={selected} onChange={setSelected} disabled={busy} placeholder="选择环境" searchable options={running.map((item) => ({ value: item.id, label: item.name, triggerLabel: item.name, searchText: `${item.name} ${item.id}` }))} /></label>
    <ErrorBanner error={environments.error} />
    {environments.isPending ? <Loading /> : environments.isSuccess && !running.length ? <p className="muted">暂无运行中的环境</p> : null}
    <SkillsPanel key={selected} id={selected} running={!!target} lockedTemplate={template} onBusyChange={setBusy} onCancel={onClose} />
  </div></Dialog>;
}
