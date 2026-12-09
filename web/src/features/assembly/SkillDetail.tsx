import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useParams, useSearchParams } from 'react-router-dom';
import { FileText, FolderOpen } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { ErrorBanner, Icon, Loading } from '../../shared/ui';
import { SkillIcon } from './SkillIcon';
import { getPublicVersion } from './public-resources-api';
import './skills.css';

type SkillFile = Schemas['SkillFile'];

export default function SkillDetail() {
  const { id = '' } = useParams();
  return <SkillContent key={id} id={id} />;
}

function SkillContent({ id }: { id: string }) {
  const [params] = useSearchParams();
  const shared = id.startsWith('public-');
  const detail = useQuery({ queryKey: ['skill', id], queryFn: async () => {
    if (!shared) return readJson<{ skill: Schemas['Skill']; files: SkillFile[] }>(await authedFetch(`/v1/skills/${encodeURIComponent(id)}`));
    const version = await getPublicVersion(id);
    if (!version.skill || !version.files) throw new Error('Skill 内容不可用');
    return { skill: version.skill, files: version.files };
  } });
  const files = detail.data?.files ?? [];
  return <div className="page skill-detail-page">
    <div className="page-head"><div className="skill-detail-heading">{detail.data ? <SkillIcon name={detail.data.skill.name} /> : null}<h1>{detail.data?.skill.name ?? 'Skill'}</h1></div><Link className="btn skill-back-button" to={`/skills?${shared ? 'view=shared' : 'tab=content'}${params.get('scope') === 'management' ? '&scope=management' : ''}`}><Icon name="arrow-left" size={16} />返回</Link></div>
    <ErrorBanner error={detail.error} />
    {detail.isPending ? <Loading /> : detail.data ? <SkillFiles files={files} /> : null}
  </div>;
}

export function SkillFiles({ files }: { files: SkillFile[] }) {
  const [selected, setSelected] = useState('SKILL.md');
  const file = files.find((item) => item.path === selected);
  return <div className="skill-file-browser">
    <aside className="skill-file-sidebar" aria-label="skill 文件"><div className="skill-file-sidebar-head">文件</div><FileTree files={files} selected={selected} onSelect={setSelected} /></aside>
    <section className="skill-file-content" aria-label="文件内容"><header><FileText size={16} /><span>{selected}</span></header>{file ? <FileBody key={file.path} file={file} /> : <p className="muted">文件不存在</p>}</section>
  </div>;
}

function FileTree({ files, prefix = '', selected, onSelect }: { files: SkillFile[]; prefix?: string; selected: string; onSelect: (path: string) => void }) {
  const names = [...new Set(files.filter((file) => file.path.startsWith(prefix)).map((file) => file.path.slice(prefix.length).split('/')[0]!))].sort((a, b) => a === 'SKILL.md' ? -1 : b === 'SKILL.md' ? 1 : a.localeCompare(b));
  return <ul className="skill-file-tree">{names.map((name) => {
    const path = prefix + name;
    const file = files.some((item) => item.path === path);
    return <li key={path}>{file ? <button aria-current={selected === path ? 'true' : undefined} onClick={() => onSelect(path)}><FileText size={16} /><span>{name}</span></button> : <details open={selected.startsWith(`${path}/`)}><summary><FolderOpen size={16} /><span>{name}</span></summary><FileTree files={files} prefix={`${path}/`} selected={selected} onSelect={onSelect} /></details>}</li>;
  })}</ul>;
}

function FileBody({ file }: { file: SkillFile }) {
  const bytes = Uint8Array.from(atob(file.data), (char) => char.charCodeAt(0));
  let text: string;
  try {
    text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
    if (text.includes('\0')) return <p className="skill-binary-notice">二进制文件 · {bytes.length.toLocaleString()} B</p>;
  } catch { return <p className="skill-binary-notice">二进制文件 · {bytes.length.toLocaleString()} B</p>; }
  return <pre className="skill-file-text"><code>{text}</code></pre>;
}
