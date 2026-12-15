import { useRef, useState } from 'react';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { FormField, SegmentedControl } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { SkillIcon } from './SkillIcon';

type Skill = Schemas['Skill'];
type ImportRequest = Schemas['SkillImportRequest'];
type Candidate = Schemas['SkillImportPreview']['candidates'][number];
type Selection = NonNullable<ImportRequest['selections']>[number];

export function SkillImportDialog({
  skills,
  onClose,
  onSaved,
}: {
  skills: Skill[];
  onClose: () => void;
  onSaved: () => void;
}) {
  const toast = useToast();
  const [mode, setMode] = useState<'folder' | 'github'>('folder');
  const [folder, setFolder] = useState('');
  const [repository, setRepository] = useState('');
  const [ref, setRef] = useState('');
  const [identified, setIdentified] = useState<{ request: ImportRequest; candidates: Candidate[] } | null>(null);
  const [selected, setSelected] = useState<string[]>([]);
  const [targets, setTargets] = useState<Record<string, string>>({});
  const [added, setAdded] = useState<string[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const remaining = identified?.candidates.filter((item) => !added.includes(item.path)) ?? [];
  const chosen = remaining.filter((item) => selected.includes(item.path));
  const remainingHasUpdates = remaining.some((item) => Boolean(targets[item.path]));
  const chosenHasUpdates = chosen.some((item) => Boolean(targets[item.path]));

  function batchLabel(batch: Candidate[], fallback: string) {
    const updates = batch.filter((item) => targets[item.path]).length;
    return updates
      ? [batch.length > updates && `添加 ${batch.length - updates} 项`, `更新 ${updates} 项`]
          .filter(Boolean)
          .join('、')
      : fallback;
  }

  function reset() {
    setIdentified(null);
    setSelected([]);
    setTargets({});
    setAdded([]);
    setError(null);
  }

  async function identify(files?: File[]) {
    reset();
    setBusy(true);
    try {
      const request: ImportRequest = {};
      if (mode === 'github') {
        request.repository = repository.trim();
        request.ref = ref.trim();
      } else {
        const local = files ?? [];
        const roots = local
          .filter((file) => file.name === 'SKILL.md')
          .map((file) => (file.webkitRelativePath || file.name).slice(0, -'SKILL.md'.length));
        const contents = local.filter((file) =>
          roots.some((root) => (file.webkitRelativePath || file.name).startsWith(root)),
        );
        if (!contents.length) throw new Error('所选目录中没有找到 SKILL.md');
        if (contents.reduce((sum, file) => sum + file.size, 0) > 16 * 1024 * 1024) {
          throw new Error('所选 skill 总量超过 16 MiB');
        }
        request.files = await Promise.all(
          contents.map(async (file) => {
            const bytes = new Uint8Array(await file.arrayBuffer());
            let binary = '';
            for (let offset = 0; offset < bytes.length; offset += 8192) {
              binary += String.fromCharCode(...bytes.subarray(offset, offset + 8192));
            }
            return { path: file.webkitRelativePath || file.name, mode: 420, data: btoa(binary) };
          }),
        );
      }
      const preview = await readJson<Schemas['SkillImportPreview']>(
        await authedFetch('/v1/skill-imports/preview', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(request),
        }),
      );
      if (mode === 'github') {
        request.repository = preview.source.repository;
        request.ref = preview.source.commit;
      }
      setIdentified({ request, candidates: preview.candidates });
      setSelected(preview.candidates.map((item) => item.path));
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function importCandidates(candidates: Candidate[]) {
    if (!identified) return;
    setBusy(true);
    setError(null);
    const selections: Selection[] = candidates.map((candidate) => {
      const existing = skills.find((skill) => skill.id === targets[candidate.path]);
      return {
        path: candidate.path,
        digest: candidate.digest,
        name: candidate.name,
        directory: existing?.directory ?? candidate.name,
        ...(existing ? { id: existing.id, revision: existing.revision } : {}),
      };
    });
    try {
      await readJson(
        await authedFetch('/v1/skill-imports/import', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ ...identified.request, selections }),
        }),
      );
      setAdded((old) => [...old, ...candidates.map((item) => item.path)]);
      const updatedCount = candidates.filter((candidate) => Boolean(targets[candidate.path])).length;
      const addedCount = candidates.length - updatedCount;
      const parts = [addedCount > 0 ? `导入 ${addedCount} 项` : '', updatedCount > 0 ? `更新 ${updatedCount} 项` : ''].filter(Boolean);
      toast.success(`已${parts.join('、')} Skill`);
      onSaved();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title="导入 Skill" onDismiss={onClose} dismissDisabled={busy} wide>
      <div className="stack">
        <div>
          <SegmentedControl
            ariaLabel="导入来源"
            value={mode}
            onChange={(next) => {
              if (busy) return;
              setMode(next);
              if (next === 'folder') setFolder('');
              reset();
            }}
            options={[
              {
                value: 'folder',
                label: (
                  <>
                    <Icon name="folder" size={14} />
                    本地目录
                  </>
                ),
              },
              {
                value: 'github',
                label: (
                  <>
                    <Icon name="derive" size={14} />
                    GitHub
                  </>
                ),
              },
            ]}
          />
        </div>

        {mode === 'folder' ? (
          <div>
            <input
              hidden
              aria-label="选择本地目录"
              type="file"
              multiple
              ref={(element) => {
                input.current = element;
                element?.setAttribute('webkitdirectory', '');
              }}
              onChange={(event) => {
                const files = Array.from(event.target.files ?? []);
                if (!files.length) return;
                setFolder(files[0]!.webkitRelativePath.split('/')[0] || '本地目录');
                void identify(files);
                event.target.value = '';
              }}
            />
            <button
              type="button"
              className="empty-state empty-state-compact"
              style={{ width: '100%' }}
              disabled={busy}
              onClick={() => input.current?.click()}
            >
              <div className="empty-state-icon" aria-hidden="true">
                <Icon name="folder" size={20} />
              </div>
              <h3>{busy ? '正在识别…' : folder || '选择本地目录'}</h3>
            </button>
          </div>
        ) : (
          <div className="card-subtle stack">
            <FormField label="GitHub 仓库" htmlFor="skill-github-repo">
              <input
                id="skill-github-repo"
                className="input"
                value={repository}
                disabled={busy}
                placeholder="https://github.com/owner/repository"
                onChange={(event) => {
                  setRepository(event.target.value);
                  reset();
                }}
              />
            </FormField>
            <div className="row" style={{ alignItems: 'flex-end' }}>
              <div style={{ flex: 1, minWidth: 160 }}>
                <FormField
                  label={
                    <>
                      分支 / Tag <span className="muted">（可选）</span>
                    </>
                  }
                  htmlFor="skill-github-ref"
                >
                  <input
                    id="skill-github-ref"
                    className="input"
                    value={ref}
                    disabled={busy}
                    placeholder="默认分支"
                    onChange={(event) => {
                      setRef(event.target.value);
                      reset();
                    }}
                  />
                </FormField>
              </div>
              <button
                type="button"
                className="btn btn-primary"
                disabled={busy || !repository.trim()}
                onClick={() => void identify()}
              >
                <Icon name="search" size={14} />
                {busy ? '正在识别…' : '识别 skill'}
              </button>
            </div>
          </div>
        )}

        <ErrorBanner error={error} />

        {identified ? (
          identified.candidates.length ? (
            <div className="resource-list">
              <div className="resource-row" style={{ background: 'var(--bg-subtle)' }}>
                <label className="checkbox-row">
                  <input
                    type="checkbox"
                    aria-label="全选 skill"
                    disabled={busy || !remaining.length}
                    checked={!!remaining.length && chosen.length === remaining.length}
                    onChange={(event) =>
                      setSelected(event.target.checked ? remaining.map((item) => item.path) : [])
                    }
                  />
                  <strong>识别到 {identified.candidates.length} 个 skill</strong>
                </label>
                <span className="muted small">
                  {added.length ? `已添加 ${added.length} 项` : `已选 ${chosen.length} 项`}
                </span>
              </div>
              <div style={{ maxHeight: 320, overflowY: 'auto' }}>
                {identified.candidates.map((candidate) => {
                  const done = added.includes(candidate.path);
                  const matches = skills.filter((skill) => skill.directory === candidate.name);
                  return (
                    <div
                      className="resource-row"
                      key={candidate.path}
                      style={{
                        borderTop: '1px solid var(--border-subtle)',
                        opacity: done ? 0.75 : undefined,
                      }}
                    >
                      <div className="row" style={{ flex: 1, minWidth: 0, flexWrap: 'nowrap', gap: 12 }}>
                        <input
                          type="checkbox"
                          aria-label={`选择 ${candidate.name}`}
                          disabled={busy || done}
                          checked={!done && selected.includes(candidate.path)}
                          onChange={(event) =>
                            setSelected((old) =>
                              event.target.checked
                                ? [...old, candidate.path]
                                : old.filter((path) => path !== candidate.path),
                            )
                          }
                        />
                        <SkillIcon name={candidate.name} />
                        <div className="stack-sm" style={{ flex: 1, minWidth: 0, gap: 4 }}>
                          <strong style={{ overflowWrap: 'anywhere' }}>{candidate.name}</strong>
                          <span
                            className="muted small mono"
                            style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                          >
                            {candidate.path} · {candidate.files} 个文件
                          </span>
                          {!done && matches.length ? (
                            <SelectMenu
                              ariaLabel={`导入目标 ${candidate.name}`}
                              value={targets[candidate.path] ?? ''}
                              disabled={busy}
                              placeholder="添加为新 Skill"
                              onChange={(id) => setTargets((old) => ({ ...old, [candidate.path]: id }))}
                              options={[
                                { value: '', label: '添加为新 Skill' },
                                ...matches.map((skill) => ({
                                  value: skill.id,
                                  label: `更新 ${skill.name}`,
                                  note: `${skill.source.repository ?? skill.source.path ?? '本地'} · ${skill.id}`,
                                })),
                              ]}
                            />
                          ) : null}
                        </div>
                      </div>
                      {done ? (
                        <span className="badge badge-ok skill-added">
                          <Icon name="check" size={13} />
                          已添加
                        </span>
                      ) : targets[candidate.path] ? (
                        <ActionButton
                          tone="primary"
                          variant="default"
                          size="small"
                          label="更新"
                          busyLabel="更新中…"
                          disabled={busy}
                          onClick={() => void importCandidates([candidate])}
                        />
                      ) : (
                        <button
                          type="button"
                          className="btn btn-small"
                          disabled={busy}
                          onClick={() => void importCandidates([candidate])}
                        >
                          添加
                        </button>
                      )}
                    </div>
                  );
                })}
              </div>
            </div>
          ) : (
            <EmptyState icon="search" compact>
              <h3>未找到 Skill</h3>
            </EmptyState>
          )
        ) : null}

        <div className="dialog-actions" style={{ justifyContent: 'space-between' }}>
          <button type="button" className="btn" disabled={busy} onClick={onClose}>
            {added.length ? '完成' : '取消'}
          </button>
          <div className="row skill-actions">
            {identified && remaining.length ? (
              <>
                {remainingHasUpdates ? (
                  <ActionButton
                    tone="primary"
                    variant="default"
                    size="default"
                    label={batchLabel(remaining, '全部添加')}
                    busyLabel="导入中…"
                    disabled={busy}
                    onClick={() => void importCandidates(remaining)}
                  />
                ) : (
                  <button type="button" className="btn" disabled={busy} onClick={() => void importCandidates(remaining)}>
                    {batchLabel(remaining, '全部添加')}
                  </button>
                )}
                {chosenHasUpdates ? (
                  <ActionButton
                    tone="primary"
                    variant="default"
                    size="default"
                    icon="plus"
                    label={batchLabel(chosen, `添加所选${chosen.length ? ` (${chosen.length})` : ''}`)}
                    busyLabel="导入中…"
                    disabled={busy || !chosen.length}
                    onClick={() => void importCandidates(chosen)}
                  />
                ) : (
                  <button
                    type="button"
                    className="btn btn-primary"
                    disabled={busy || !chosen.length}
                    onClick={() => void importCandidates(chosen)}
                  >
                    <Icon name="plus" size={14} />
                    {batchLabel(chosen, `添加所选${chosen.length ? ` (${chosen.length})` : ''}`)}
                  </button>
                )}
              </>
            ) : null}
          </div>
        </div>
      </div>
    </Dialog>
  );
}
