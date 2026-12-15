import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useParams, useSearchParams } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Loading, PageHeader, PageShell } from '@/components/Layout';
import { SkillIcon } from './SkillIcon';
import { getPublicVersion } from '@/features/resources/public-resources-api';

type SkillFile = Schemas['SkillFile'];

export default function SkillDetail() {
  const { id = '' } = useParams();
  return <SkillContent key={id} id={id} />;
}

function SkillContent({ id }: { id: string }) {
  const [params] = useSearchParams();
  const shared = id.startsWith('public-');
  const detail = useQuery({
    queryKey: ['skill', id],
    queryFn: async () => {
      if (!shared) {
        return readJson<{ skill: Schemas['Skill']; files: SkillFile[] }>(
          await authedFetch(`/v1/skills/${encodeURIComponent(id)}`),
        );
      }
      const version = await getPublicVersion(id);
      if (!version.skill || !version.files) throw new Error('Skill 内容不可用');
      return { skill: version.skill, files: version.files };
    },
  });
  const files = detail.data?.files ?? [];
  const backHref = `/skills?${shared ? 'view=shared' : 'tab=content'}${params.get('scope') === 'management' ? '&scope=management' : ''}`;

  return (
    <PageShell width="full">
      <PageHeader
        title={
          <span className="row" style={{ gap: 10 }}>
            {detail.data ? <SkillIcon name={detail.data.skill.name} /> : null}
            <span style={{ overflowWrap: 'anywhere' }}>{detail.data?.skill.name ?? 'Skill'}</span>
          </span>
        }
        actions={
          <Link className="btn" to={backHref}>
            <Icon name="arrow-left" size={15} />
            返回
          </Link>
        }
      />
      <ErrorBanner error={detail.error} />
      {detail.isPending ? <Loading /> : detail.data ? <SkillFiles files={files} /> : null}
    </PageShell>
  );
}

function SkillFiles({ files }: { files: SkillFile[] }) {
  const [selected, setSelected] = useState('SKILL.md');
  const file = files.find((item) => item.path === selected);
  return (
    <div className="skill-detail-layout">
      <aside className="skill-file-pane" aria-label="skill 文件">
        <header className="skill-pane-head skill-file-sidebar-head">
          <Icon name="folder" size={14} />
          <span>文件</span>
        </header>
        <FileTree files={files} selected={selected} onSelect={setSelected} />
      </aside>
      <section className="skill-viewer-pane" aria-label="文件内容">
        <header className="skill-pane-head">
          <Icon name="file" size={14} />
          <span className="mono" style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
            {selected}
          </span>
        </header>
        {file ? (
          <FileBody key={file.path} file={file} />
        ) : (
          <p className="muted small" style={{ padding: 24 }}>
            文件不存在
          </p>
        )}
      </section>
    </div>
  );
}

function FileTree({
  files,
  prefix = '',
  selected,
  onSelect,
}: {
  files: SkillFile[];
  prefix?: string;
  selected: string;
  onSelect: (path: string) => void;
}) {
  const names = [
    ...new Set(
      files
        .filter((file) => file.path.startsWith(prefix))
        .map((file) => file.path.slice(prefix.length).split('/')[0]!),
    ),
  ].sort((a, b) => (a === 'SKILL.md' ? -1 : b === 'SKILL.md' ? 1 : a.localeCompare(b)));

  return (
    <ul
      className="skill-file-tree"
      style={
        prefix
          ? { padding: '2px 0 2px 12px', border: 0, background: 'transparent', maxHeight: 'none' }
          : undefined
      }
    >
      {names.map((name) => {
        const path = prefix + name;
        const isFile = files.some((item) => item.path === path);
        return (
          <li key={path}>
            {isFile ? (
              <button
                type="button"
                className={`skill-file-btn${selected === path ? ' active' : ''}`}
                aria-current={selected === path ? 'true' : undefined}
                onClick={() => onSelect(path)}
              >
                <Icon name="file" size={15} />
                <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{name}</span>
              </button>
            ) : (
              <details open={selected.startsWith(`${path}/`)}>
                <summary className="skill-file-btn" style={{ listStyle: 'none' }}>
                  <Icon name="folder" size={15} />
                  <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{name}</span>
                </summary>
                <FileTree files={files} prefix={`${path}/`} selected={selected} onSelect={onSelect} />
              </details>
            )}
          </li>
        );
      })}
    </ul>
  );
}

function FileBody({ file }: { file: SkillFile }) {
  const bytes = Uint8Array.from(atob(file.data), (char) => char.charCodeAt(0));
  let text: string;
  try {
    text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
    if (text.includes('\0')) {
      return (
        <p className="skill-binary-notice muted small" style={{ padding: 24 }}>
          二进制文件 · {bytes.length.toLocaleString()} B
        </p>
      );
    }
  } catch {
    return (
      <p className="skill-binary-notice muted small" style={{ padding: 24 }}>
        二进制文件 · {bytes.length.toLocaleString()} B
      </p>
    );
  }
  return (
    <pre className="skill-file-text skill-viewer-body">
      <code>{text}</code>
    </pre>
  );
}
