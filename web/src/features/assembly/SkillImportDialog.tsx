import { useRef, useState } from 'react';
import { Check, FolderOpen, GithubLogo, MagnifyingGlass } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Icon, SelectMenu } from '../../shared/ui';
import { SkillIcon } from './SkillIcon';

type Skill = Schemas['Skill'];
type ImportRequest = Schemas['SkillImportRequest'];
type Candidate = Schemas['SkillImportPreview']['candidates'][number];
type Selection = NonNullable<ImportRequest['selections']>[number];

export function SkillImportDialog({ skills, onClose, onSaved }: { skills: Skill[]; onClose: () => void; onSaved: () => void }) {
  const [mode, setMode] = useState<'folder' | 'github'>('folder');
  const [folder, setFolder] = useState('');
  const [repository, setRepository] = useState('');
  const [ref, setRef] = useState('');
  const [identified, setIdentified] = useState<{ request: ImportRequest; candidates: Candidate[] } | null>(null);
  const [selected, setSelected] = useState<string[]>([]);
  const [targets, setTargets] = useState<Record<string, string>>({});
  const [added, setAdded] = useState<string[]>([]);
  const [confirming, setConfirming] = useState<Candidate[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const remaining = identified?.candidates.filter((item) => !added.includes(item.path)) ?? [];
  const chosen = remaining.filter((item) => selected.includes(item.path));
  function batchLabel(batch: Candidate[], fallback: string) {
    const updates = batch.filter(item => targets[item.path]).length;
    return updates ? [batch.length > updates && `添加 ${batch.length - updates} 项`, `更新 ${updates} 项`].filter(Boolean).join('、') : fallback;
  }

  function reset() {
    setIdentified(null); setSelected([]); setTargets({}); setAdded([]); setError(null);
  }
  async function identify(files?: File[]) {
    reset(); setBusy(true);
    try {
      const request: ImportRequest = {};
      if (mode === 'github') {
        request.repository = repository.trim(); request.ref = ref.trim();
      } else {
        const local = files ?? [];
        const roots = local.filter((file) => file.name === 'SKILL.md').map((file) => (file.webkitRelativePath || file.name).slice(0, -'SKILL.md'.length));
        const contents = local.filter((file) => roots.some((root) => (file.webkitRelativePath || file.name).startsWith(root)));
        if (!contents.length) throw new Error('所选目录中没有找到 SKILL.md');
        if (contents.reduce((sum, file) => sum + file.size, 0) > 16 * 1024 * 1024) throw new Error('所选 skill 总量超过 16 MiB');
        request.files = await Promise.all(contents.map(async (file) => {
          const bytes = new Uint8Array(await file.arrayBuffer());
          let binary = '';
          for (let offset = 0; offset < bytes.length; offset += 8192) binary += String.fromCharCode(...bytes.subarray(offset, offset + 8192));
          return { path: file.webkitRelativePath || file.name, mode: 420, data: btoa(binary) };
        }));
      }
      const preview = await readJson<Schemas['SkillImportPreview']>(await authedFetch('/v1/skill-imports/preview', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(request),
      }));
      if (mode === 'github') { request.repository = preview.source.repository; request.ref = preview.source.commit; }
      setIdentified({ request, candidates: preview.candidates });
      setSelected(preview.candidates.map((item) => item.path));
    } catch (err) { setError(err); } finally { setBusy(false); }
  }
  async function importCandidates(candidates: Candidate[]) {
    if (!identified) return;
    setConfirming(null); setBusy(true); setError(null);
    const selections: Selection[] = candidates.map((candidate) => {
      const existing = skills.find((skill) => skill.id === targets[candidate.path]);
      return { path: candidate.path, digest: candidate.digest, name: candidate.name, directory: existing?.directory ?? candidate.name, ...(existing ? { id: existing.id, revision: existing.revision } : {}) };
    });
    try {
      await readJson(await authedFetch('/v1/skill-imports/import', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ...identified.request, selections }),
      }));
      setAdded((old) => [...old, ...candidates.map((item) => item.path)]);
      onSaved();
    } catch (err) { setError(err); } finally { setBusy(false); }
  }
  function add(candidates: Candidate[]) {
    if (candidates.some((item) => targets[item.path])) setConfirming(candidates);
    else void importCandidates(candidates);
  }
  return <Dialog title="导入 Skill" onDismiss={onClose} dismissDisabled={busy} wide className="skill-import-dialog">
    <div className="skill-import">
      <div className="skill-source-tabs" role="group" aria-label="导入来源">
        <button aria-pressed={mode === 'folder'} disabled={busy} onClick={() => { setMode('folder'); setFolder(''); reset(); }}><FolderOpen size={20} />本地目录</button>
        <button aria-pressed={mode === 'github'} disabled={busy} onClick={() => { setMode('github'); reset(); }}><GithubLogo size={20} />GitHub</button>
      </div>
      <div className="skill-import-source">{mode === 'folder' ? <>
        <input className="skill-folder-input" aria-label="选择本地目录" type="file" multiple ref={(element) => { input.current = element; element?.setAttribute('webkitdirectory', ''); }} onChange={(event) => {
          const files = Array.from(event.target.files ?? []);
          if (!files.length) return;
          setFolder(files[0]!.webkitRelativePath.split('/')[0] || '本地目录');
          void identify(files);
          event.target.value = '';
        }} />
        <button className="skill-folder-picker" disabled={busy} onClick={() => input.current?.click()}>
          <span className="skill-folder-art"><FolderOpen size={32} weight="duotone" /></span>
          <strong>{busy ? '正在识别…' : folder || '选择本地目录'}</strong>
        </button>
      </> : <div className="skill-github-form">
        <label className="form-field"><span>GitHub 仓库</span><div className="skill-repository-input"><GithubLogo size={19} /><input value={repository} disabled={busy} placeholder="https://github.com/owner/repository" onChange={(event) => { setRepository(event.target.value); reset(); }} /></div></label>
        <div className="skill-github-actions"><label className="form-field"><span>分支 / Tag <span className="muted">（可选）</span></span><input value={ref} disabled={busy} placeholder="默认分支" onChange={(event) => { setRef(event.target.value); reset(); }} /></label><button className="btn btn-primary" disabled={busy || !repository.trim()} onClick={() => void identify()}><MagnifyingGlass size={16} />{busy ? '正在识别…' : '识别 skill'}</button></div>
      </div>}</div>
      <ErrorBanner error={error} />
      {identified ? identified.candidates.length ? <div className="skill-import-results">
        <div className="skill-import-results-head"><label className="skill-check"><input type="checkbox" aria-label="全选 skill" disabled={busy || !remaining.length} checked={!!remaining.length && chosen.length === remaining.length} onChange={(event) => setSelected(event.target.checked ? remaining.map((item) => item.path) : [])} /><strong>识别到 {identified.candidates.length} 个 skill</strong></label><span className="muted">{added.length ? `已添加 ${added.length} 项` : `已选 ${chosen.length} 项`}</span></div>
        <div className="skill-candidate-list">{identified.candidates.map((candidate) => {
          const done = added.includes(candidate.path);
          const matches = skills.filter((skill) => skill.directory === candidate.name);
          return <div className={`skill-candidate${done ? ' added' : ''}`} key={candidate.path}>
            <input type="checkbox" aria-label={`选择 ${candidate.name}`} disabled={busy || done} checked={!done && selected.includes(candidate.path)} onChange={(event) => setSelected((old) => event.target.checked ? [...old, candidate.path] : old.filter((path) => path !== candidate.path))} />
            <SkillIcon name={candidate.name} />
            <div className="skill-candidate-info"><strong>{candidate.name}</strong><span className="resource-meta">{candidate.path} <span>· {candidate.files} 个文件</span></span>
              {!done && matches.length ? <SelectMenu ariaLabel={`导入目标 ${candidate.name}`} value={targets[candidate.path] ?? ''} disabled={busy} placeholder="添加为新 Skill" onChange={(id) => setTargets((old) => ({ ...old, [candidate.path]: id }))} options={[{ value: '', label: '添加为新 Skill' }, ...matches.map((skill) => ({ value: skill.id, label: `更新 ${skill.name}`, note: `${skill.source.repository ?? skill.source.path ?? '本地'} · ${skill.id}` }))]} /> : null}
            </div>
            {done ? <span className="skill-added"><Check size={16} />已添加</span> : <button className="btn btn-small" disabled={busy} onClick={() => add([candidate])}>{targets[candidate.path] ? '更新' : '添加'}</button>}
          </div>;
        })}</div>
      </div> : <EmptyState icon="search"><strong>未找到 Skill</strong></EmptyState> : null}
      <div className="skill-dialog-footer"><button className="btn btn-ghost" disabled={busy} onClick={onClose}>{added.length ? '完成' : '取消'}</button><div className="skill-actions">
        {identified && remaining.length ? <><button className="btn" disabled={busy} onClick={() => add(remaining)}>{batchLabel(remaining, '全部添加')}</button><button className="btn btn-primary" disabled={busy || !chosen.length} onClick={() => add(chosen)}><Icon name="plus" size={15} />{batchLabel(chosen, `添加所选${chosen.length ? ` (${chosen.length})` : ''}`)}</button></> : null}
      </div></div>
    </div>
    {confirming ? <Dialog title="更新 Skill" onDismiss={() => setConfirming(null)}><div className="stack"><p>将替换平台中的 {confirming.filter((item) => targets[item.path]).map((item) => { const target = skills.find((skill) => skill.id === targets[item.path]); return `${target?.name ?? item.name}（${target?.source.repository ?? target?.source.path ?? '本地'} · ${targets[item.path]}）`; }).join('、')}。已注入的环境不受影响。</p><div className="skill-dialog-footer"><button className="btn" onClick={() => setConfirming(null)}>取消</button><button className="btn btn-primary" onClick={() => void importCandidates(confirming)}>确认更新</button></div></div></Dialog> : null}
  </Dialog>;
}
