import { useState } from 'react';
import { Link, useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { authedFetch, expectNoContent, readJson } from '@/api/client';
import { injectionTargets } from '@/api/containers';
import { listSkills, listSkillTemplates } from './api';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { FormField, SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { SkillsPanel } from './SkillsPanel';
import { SkillImportDialog } from './SkillImportDialog';
import { SkillIcon, skillTagStyle } from './SkillIcon';
import { PublicCopyUpdate, ResourceWorkspace, SharedRecommendations } from '@/features/resources/ResourceLibrary';

type Skill = Schemas['Skill'];
type Template = Schemas['SkillTemplate'];

export default function Skills() {
  const client = useQueryClient();
  const [params, setParams] = useSearchParams();
  const view = params.get('view');
  const tab = params.get('tab') === 'templates' ? 'templates' : 'content';
  const skills = useQuery({ queryKey: ['skills'], queryFn: listSkills, enabled: view !== 'shared' });
  const templates = useQuery({ queryKey: ['skill-templates'], queryFn: listSkillTemplates, enabled: view !== 'shared' });
  const [keyword, setKeyword] = useState('');
  const [importing, setImporting] = useState(false);
  const [editing, setEditing] = useState<Template | 'new' | null>(null);
  const [injecting, setInjecting] = useState<Template | null>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<{ kind: 'skills' | 'skill-templates'; id: string; name: string } | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [packingTemplate, setPackingTemplate] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const toast = useToast();
  const allSkills = skills.data?.items ?? [];
  const needle = keyword.trim().toLowerCase();
  const visibleTemplates = (templates.data?.items ?? []).filter((item) => item.name.toLowerCase().includes(needle));
  const visibleSkills = allSkills.filter((item) => item.name.toLowerCase().includes(needle));
  const activeQuery = tab === 'templates' ? templates : skills;
  const isEmpty = activeQuery.isSuccess && activeQuery.data.items.length === 0;
  const createAction = (
    <button
      type="button"
      className="btn btn-primary"
      onClick={() => (tab === 'templates' ? setEditing('new') : setImporting(true))}
    >
      <Icon name={tab === 'templates' ? 'plus' : 'upload'} size={15} />
      {tab === 'templates' ? '新建模板' : '导入 Skill'}
    </button>
  );

  function refresh() {
    void client.invalidateQueries({ queryKey: ['skill'] });
    void client.invalidateQueries({ queryKey: ['skills'] });
    void client.invalidateQueries({ queryKey: ['skill-templates'] });
  }

  async function remove(kind: 'skills' | 'skill-templates', id: string, name: string) {
    setDeletingId(id);
    setDeleteError(null);
    try {
      await expectNoContent(await authedFetch(`/v1/${kind}/${id}`, { method: 'DELETE' }));
      setConfirmDelete(null);
      refresh();
      toast.success(`已删除${kind === 'skills' ? ' Skill' : '模板'}「${name}」`);
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingId(null);
    }
  }

  async function packAllSkillsToTemplate(openTemplatesTab = false) {
    if (packingTemplate || allSkills.length === 0) return;
    setPackingTemplate(true);
    setError(null);
    try {
      await readJson(
        await authedFetch('/v1/skill-templates', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ name: '默认 Skill 模板', members: allSkills.map((s) => s.id) }),
        }),
      );
      refresh();
      toast.success(`已将 ${allSkills.length} 个 Skill 打包为「默认 Skill 模板」`);
      if (openTemplatesTab) {
        setParams((current) => {
          const next = new URLSearchParams(current);
          next.set('tab', 'templates');
          next.delete('view');
          return next;
        });
      }
    } catch (err) {
      setError(err);
    } finally {
      setPackingTemplate(false);
    }
  }

  const showToolbar = !isEmpty || keyword.trim() !== '' || Boolean(activeQuery.error);

  return (
    <ResourceWorkspace kind="skill" actions={activeQuery.data?.items.length ? createAction : null}>
      {showToolbar ? (
        <div className="page-toolbar">
          <SearchInput
            value={keyword}
            onChange={setKeyword}
            ariaLabel="搜索 skill"
            placeholder={tab === 'templates' ? '搜索模板' : '搜索 skill'}
          />
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新 skill"
            onClick={() => {
              void skills.refetch();
              void templates.refetch();
            }}
            disabled={skills.isFetching || templates.isFetching}
          >
            <Icon name="refresh" size={14} className={skills.isFetching || templates.isFetching ? 'spin' : undefined} />
          </button>
        </div>
      ) : null}
      {tab === 'content' && allSkills.length > 0 && templates.isSuccess && templates.data.items.length === 0 ? (
        <div className="env-inline-helper">
          <span className="small">
            已有 {allSkills.length} 个 Skill，打包成组合模板后即可一键注入到常驻环境。
          </span>
          <button
            type="button"
            className="btn btn-small"
            disabled={packingTemplate}
            onClick={() => void packAllSkillsToTemplate(true)}
          >
            <Icon name={packingTemplate ? 'spinner' : 'plus'} size={13} className={packingTemplate ? 'spin' : undefined} />
            {packingTemplate ? '打包中…' : '一键打包为默认模板'}
          </button>
        </div>
      ) : null}
      <ErrorBanner
        error={error ?? activeQuery.error ?? (tab === 'templates' && templates.data?.items.length ? skills.error : null)}
      />
      {activeQuery.isPending ? (
        <Loading />
      ) : !activeQuery.data ? null : tab === 'templates' ? (
        visibleTemplates.length ? (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>模板</th>
                  <th>skill</th>
                  <th className="col-actions">操作</th>
                </tr>
              </thead>
              <tbody>
                {visibleTemplates.map((template) => (
                  <tr key={template.id}>
                    <td>
                      <button
                        type="button"
                        className="table-primary-btn"
                        onClick={() => setEditing(template)}
                      >
                        <span className="table-primary-title" style={{ fontWeight: 'var(--weight-medium)' }}>
                          {template.name}
                        </span>
                      </button>
                    </td>
                    <td>
                      <div className="row" style={{ gap: 6 }}>
                        {template.members.slice(0, 4).map((id) => {
                          const name = allSkills.find((skill) => skill.id === id)?.name ?? id;
                          return (
                            <span
                              className="chip"
                              style={{
                                ...skillTagStyle(name),
                                maxWidth: 160,
                                overflow: 'hidden',
                                textOverflow: 'ellipsis',
                              }}
                              key={id}
                            >
                              {name}
                            </span>
                          );
                        })}
                        {!template.members.length ? <span className="muted">—</span> : null}
                      </div>
                    </td>
                    <td className="col-actions">
                      <div className="table-actions skill-actions">
                        <button type="button" className="btn btn-ghost btn-small" onClick={() => setInjecting(template)}>
                          <Icon name="upload" size={14} /> 注入
                        </button>
                        <button
                          type="button"
                          className="btn btn-ghost btn-small"
                          aria-label={`编辑 ${template.name}`}
                          onClick={() => setEditing(template)}
                        >
                          <Icon name="edit" size={14} /> 编辑
                        </button>
                        <ActionButton
                          icon="trash"
                          label="删除"
                          busyLabel="删除中…"
                          ariaLabel={`删除 ${template.name}`}
                          disabled={deletingId !== null}
                          busy={deletingId === template.id}
                          onClick={() => {
                            setDeleteError(null);
                            setConfirmDelete({ kind: 'skill-templates', id: template.id, name: template.name });
                          }}
                        />
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <div className="stack">
            <EmptyState icon={isEmpty ? 'skill' : 'search'}>
              <h3>{isEmpty ? '暂无组合模板' : '没有匹配的模板'}</h3>
              {isEmpty ? <p>把常用 Skill 打包成模板，一键注入到常驻环境。</p> : null}
              {isEmpty ? (
                <div className="row" style={{ gap: 8 }}>
                  {allSkills.length > 0 ? (
                    <button
                      type="button"
                      className="btn btn-primary"
                      disabled={packingTemplate}
                      onClick={() => void packAllSkillsToTemplate()}
                    >
                      <Icon name={packingTemplate ? 'spinner' : 'plus'} size={14} className={packingTemplate ? 'spin' : undefined} />
                      {packingTemplate ? '打包中…' : `一键打包已有 ${allSkills.length} 个 Skill`}
                    </button>
                  ) : null}
                  {createAction}
                </div>
              ) : (
                <button type="button" className="btn" onClick={() => setKeyword('')}>
                  清空搜索
                </button>
              )}
            </EmptyState>
            {isEmpty ? <SharedRecommendations kind="skill" /> : null}
          </div>
        )
      ) : visibleSkills.length ? (
        <div className="card-grid">
          {visibleSkills.map((skill) => (
            <article className="card card-compact stack-sm" key={skill.id}>
              <div className="skill-card-head">
                <Link
                  className="skill-card-title"
                  style={{ fontWeight: 'var(--weight-medium)' }}
                  to={`/skills/${encodeURIComponent(skill.id)}${params.get('scope') === 'management' ? '?scope=management' : ''}`}
                >
                  <SkillIcon name={skill.name} />
                  <strong style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                    {skill.name}
                  </strong>
                </Link>
                <div className="skill-card-actions skill-actions">
                  <PublicCopyUpdate kind="skill" id={skill.id} name={skill.name} copyStatus={skill.publicCopyStatus} />
                  <ActionButton
                    icon="trash"
                    label="删除"
                    busyLabel="删除中…"
                    ariaLabel={`删除 ${skill.name}`}
                    disabled={deletingId !== null}
                    busy={deletingId === skill.id}
                    onClick={() => {
                      setDeleteError(null);
                      setConfirmDelete({ kind: 'skills', id: skill.id, name: skill.name });
                    }}
                  />
                </div>
              </div>
              <div className="row small muted skill-source" style={{ flexWrap: 'nowrap', gap: 8 }}>
                <span
                  role="img"
                  aria-label={skill.source.kind === 'github' ? 'GitHub' : '本地'}
                  style={{ display: 'inline-flex', alignItems: 'center', flexShrink: 0 }}
                >
                  <Icon name={skill.source.kind === 'github' ? 'derive' : 'folder'} size={15} />
                </span>
                {skill.source.kind === 'github' && skill.source.repository ? (
                  <a
                    style={{ overflowWrap: 'anywhere' }}
                    href={
                      skill.source.repository.startsWith('https://github.com/')
                        ? skill.source.repository
                        : `https://github.com/${skill.source.repository}`
                    }
                    target="_blank"
                    rel="noreferrer"
                  >
                    {skill.source.repository.replace(/^https:\/\/github.com\//, '')}
                  </a>
                ) : (
                  <span style={{ overflowWrap: 'anywhere' }}>{skill.source.path ?? skill.directory}</span>
                )}
              </div>
            </article>
          ))}
        </div>
      ) : (
        <div className="stack">
          <EmptyState icon={isEmpty ? 'skill' : 'search'}>
            <h3>{isEmpty ? '暂无 Skill' : '没有匹配的 Skill'}</h3>
            {isEmpty ? <p>为 Agent 扩展可复用的专业工作流与脚本。</p> : null}
            {isEmpty ? (
              createAction
            ) : (
              <button type="button" className="btn" onClick={() => setKeyword('')}>
                清空搜索
              </button>
            )}
          </EmptyState>
          {isEmpty ? <SharedRecommendations kind="skill" /> : null}
        </div>
      )}
      {importing ? <SkillImportDialog skills={allSkills} onClose={() => setImporting(false)} onSaved={refresh} /> : null}
      {editing ? (
        <TemplateDialog
          template={editing}
          skills={allSkills}
          onClose={() => setEditing(null)}
          onSaved={() => {
            refresh();
            setEditing(null);
          }}
        />
      ) : null}
      {injecting ? <InjectDialog template={injecting} onClose={() => setInjecting(null)} /> : null}
      {confirmDelete ? (
        <ConfirmDialog
          title={`删除${confirmDelete.kind === 'skills' ? ' Skill' : '模板'}「${confirmDelete.name}」？`}
          description="删除后无法恢复。"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          tone="danger"
          busy={deletingId === confirmDelete.id}
          error={deleteError}
          onCancel={() => {
            if (!deletingId) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
          onConfirm={() => void remove(confirmDelete.kind, confirmDelete.id, confirmDelete.name)}
        />
      ) : null}
    </ResourceWorkspace>
  );
}

function TemplateDialog({
  template,
  skills,
  onClose,
  onSaved,
}: {
  template: Template | 'new';
  skills: Skill[];
  onClose: () => void;
  onSaved: () => void;
}) {
  const [name, setName] = useState(template === 'new' ? '' : template.name);
  const [members, setMembers] = useState<string[]>(template === 'new' ? [] : template.members);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const allSelected = skills.length > 0 && skills.every((skill) => members.includes(skill.id));
  const dismiss = () => {
    if (!busy) onClose();
  };

  return (
    <Dialog title={template === 'new' ? '新建模板' : '编辑模板'} onDismiss={dismiss} dismissDisabled={busy}>
      <fieldset
        className="stack"
        disabled={busy}
        style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
      >
        <FormField label="名称" htmlFor="skill-template-name">
          <input
            id="skill-template-name"
            className="input"
            value={name}
            onChange={(event) => setName(event.target.value)}
          />
        </FormField>
        <div className="stack-sm">
          <div className="section-head">
            <h3>Skill</h3>
            <label className="checkbox-row">
              <input
                type="checkbox"
                aria-label="全选 Skill"
                disabled={!skills.length}
                checked={allSelected}
                ref={(input) => {
                  if (input) input.indeterminate = members.length > 0 && !allSelected;
                }}
                onChange={(event) => setMembers(event.target.checked ? skills.map((skill) => skill.id) : [])}
              />
              全选
            </label>
          </div>
          <div className="stack-sm" style={{ maxHeight: 340, overflowY: 'auto', padding: 2 }}>
            {skills.map((skill) => {
              const checked = members.includes(skill.id);
              return (
                <label
                  className={`selection-card skill-choice${checked ? ' selected' : ''}`}
                  style={{ alignItems: 'center' }}
                  key={skill.id}
                >
                  <SkillIcon name={skill.name} />
                  <span className="stack-sm" style={{ flex: 1, minWidth: 0, gap: 2 }}>
                    <span style={{ fontWeight: 'var(--weight-medium)' }}>{skill.name}</span>
                    <span className="muted small" style={{ overflowWrap: 'anywhere' }}>
                      {skill.source.repository ?? skill.source.path ?? '本地'}
                    </span>
                  </span>
                  <input
                    type="checkbox"
                    checked={checked}
                    onChange={(event) =>
                      setMembers(
                        event.target.checked
                          ? [...members, skill.id]
                          : members.filter((id) => id !== skill.id),
                      )
                    }
                  />
                </label>
              );
            })}
            {!skills.length ? <p className="muted small">暂无 skill</p> : null}
          </div>
          <div className="muted small" style={{ textAlign: 'right' }} aria-live="polite">
            已选 {members.length} 项
          </div>
        </div>
        <ErrorBanner error={error} />
        <div className="dialog-actions">
          <button type="button" className="btn" disabled={busy} onClick={dismiss}>
            取消
          </button>
          <button
            type="button"
            className="btn btn-primary"
            disabled={busy || !name.trim()}
            onClick={async () => {
              setBusy(true);
              setError(null);
              try {
                await readJson(
                  await authedFetch(
                    template === 'new' ? '/v1/skill-templates' : `/v1/skill-templates/${template.id}`,
                    {
                      method: template === 'new' ? 'POST' : 'PUT',
                      headers: { 'Content-Type': 'application/json' },
                      body: JSON.stringify({
                        name,
                        members,
                        revision: template === 'new' ? 0 : template.revision,
                      }),
                    },
                  ),
                );
                onSaved();
              } catch (err) {
                setError(err);
              } finally {
                setBusy(false);
              }
            }}
          >
            保存
          </button>
        </div>
      </fieldset>
    </Dialog>
  );
}

function InjectDialog({ template, onClose }: { template: Template; onClose: () => void }) {
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const environments = useQuery(injectionTargets);
  const running = (environments.data ?? []).filter((item) => item.status === 'running');
  const target = running.find((item) => item.id === selected);

  return (
    <Dialog title={`注入模板 · ${template.name}`} size="compact" onDismiss={onClose} dismissDisabled={busy}>
      <div className="stack">
        <FormField label="目标环境">
          <SelectMenu
            ariaLabel="选择目标环境"
            value={selected}
            onChange={setSelected}
            disabled={busy}
            placeholder="选择环境"
            searchable
            options={running.map((item) => ({
              value: item.id,
              label: item.name,
              triggerLabel: item.name,
              searchText: `${item.name} ${item.id}`,
            }))}
          />
        </FormField>
        <ErrorBanner error={environments.error} />
        {environments.isPending ? (
          <Loading />
        ) : environments.isSuccess && !running.length ? (
          <p className="muted small">暂无运行中的环境</p>
        ) : null}
        <SkillsPanel
          key={selected}
          id={selected}
          workerName={target?.name ?? selected}
          running={!!target}
          lockedTemplate={template}
          onBusyChange={setBusy}
          onAccepted={onClose}
          onCancel={onClose}
        />
      </div>
    </Dialog>
  );
}
