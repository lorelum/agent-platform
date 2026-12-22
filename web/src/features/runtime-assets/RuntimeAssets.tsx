import { useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { apiDelete, apiGet, apiSend, isRecord } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { getResidentCandidateOptional, registerResidentCandidate } from './api';
import ExecutionEnvironments from '@/features/executions/ExecutionEnvironments';
import { ActionButton, CopyButton } from '@/components/Button';
import { ErrorBanner, InfoBanner, useToast } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Disclosure, EmptyState, Loading, PageHeader, PageShell, SectionCard } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';

type Image = Schemas['FrameworkImage'];
type RuntimeTab = 'resident' | 'execution';

const TABS: Array<{ key: RuntimeTab; label: string }> = [
  { key: 'resident', label: '常驻运行组合' },
  { key: 'execution', label: '任务环境' },
];

const capabilityLabels: Readonly<Record<string, string>> = {
  ghVersion: 'gh',
  larkVersion: 'Lark CLI',
  mcpVersion: 'MCP',
  pluginInstallVersion: 'Plugin',
  workerTerminalVersion: 'Worker Terminal',
  workerSkillsVersion: 'Worker Skills',
  ompCustomImageVolumeVersion: 'OMP Custom Image Volume',
};

// Registered capability fields use the *Version naming convention in ResidentCombination.
function extractCapabilities(data: unknown): Array<[string, string]> {
  return Object.entries(isRecord(data) ? data : {}).filter(
    (entry): entry is [string, string] =>
      entry[0].endsWith('Version') && typeof entry[1] === 'string' && entry[1].length > 0,
  );
}

export default function RuntimeAssets({ initialTab = 'resident' }: { initialTab?: RuntimeTab } = {}) {
  const client = useQueryClient();
  const toast = useToast();
  const [params, setParams] = useSearchParams();
  const paramTab = params.get('tab');
  const tab: RuntimeTab = paramTab === 'resident' || paramTab === 'execution' ? paramTab : initialTab;

  function selectTab(next: RuntimeTab) {
    const nextParams = new URLSearchParams(params);
    nextParams.set('tab', next);
    if (next !== 'execution') nextParams.delete('name');
    setParams(nextParams, { replace: true });
  }

  const candidate = useQuery({
    queryKey: queryKeys.runtimeAssets.resident(),
    enabled: tab === 'resident',
    queryFn: getResidentCandidateOptional,
  });
  const capabilities = extractCapabilities(candidate.data);
  const images = useQuery({
    queryKey: ['framework-images'],
    enabled: tab === 'resident',
    queryFn: () => apiGet<Schemas['FrameworkImageList']>('/v1/framework-images'),
  });
  const executionImages = images.data?.items.filter((image) => image.framework === 'pi') ?? [];
  const legacyImages = images.data?.items.filter((image) => image.framework !== 'pi') ?? [];
  const [editingCandidate, setEditingCandidate] = useState(false);
  const [editingImage, setEditingImage] = useState<Image | 'new' | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<Image | null>(null);
  const [deletingFramework, setDeletingFramework] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [notice, setNotice] = useState('');

  async function handleDeleteImage(image: Image) {
    setDeletingFramework(image.framework);
    setDeleteError(null);
    try {
      await apiDelete(`/v1/framework-images/${encodeURIComponent(image.framework)}`);
      setConfirmDelete(null);
      toast.success(`已删除 ${image.framework} 镜像映射`);
      void client.invalidateQueries({ queryKey: ['framework-images'] });
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingFramework(null);
    }
  }

  return (
    <PageShell>
      <PageHeader
        title="运行资产"
        subtitle="登记常驻环境的镜像组合与独立任务执行镜像，供新建与升级环境使用。"
        actions={
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新运行资产"
            title="刷新运行资产"
            disabled={tab === 'resident' && (candidate.isFetching || images.isFetching)}
            onClick={() => {
              if (tab === 'resident') {
                void candidate.refetch();
                void images.refetch();
              } else {
                void client.invalidateQueries({ queryKey: queryKeys.runtimeAssets.executions() });
                void client.invalidateQueries({ queryKey: ['execution-environment'] });
              }
            }}
          >
            <Icon
              name="refresh"
              size={14}
              className={tab === 'resident' && (candidate.isFetching || images.isFetching) ? 'spin' : undefined}
            />
          </button>
        }
      />

      <div className="tabs" role="tablist" aria-label="运行资产">
        {TABS.map((item) => (
          <button
            key={item.key}
            type="button"
            role="tab"
            id={`runtime-assets-tab-${item.key}`}
            aria-selected={tab === item.key}
            aria-controls="runtime-assets-panel"
            className={`tab${tab === item.key ? ' active' : ''}`}
            onClick={() => selectTab(item.key)}
          >
            {item.label}
          </button>
        ))}
      </div>

      <div role="tabpanel" id="runtime-assets-panel" aria-labelledby={`runtime-assets-tab-${tab}`}>
        {tab === 'resident' ? (
          <div className="stack">
            {notice ? <InfoBanner title={notice} /> : null}

            <SectionCard
              title="常驻运行组合"
              actions={
                candidate.data ? (
                  <button
                    type="button"
                    className="btn btn-primary btn-small"
                    disabled={candidate.isPending}
                    onClick={() => setEditingCandidate(true)}
                  >
                    <Icon name="edit" size={14} /> 登记候选
                  </button>
                ) : null
              }
            >
              <div className="stack">
                <ErrorBanner error={candidate.error} />
                {candidate.isPending ? (
                  <Loading />
                ) : candidate.data ? (
                  <>
                    <div className="table-wrap">
                      <table className="table">
                        <thead>
                          <tr>
                            <th>组件</th>
                            <th>版本</th>
                            <th>镜像仓库</th>
                          </tr>
                        </thead>
                        <tbody>
                          {[['公共基座', candidate.data.base], ...Object.entries(candidate.data.agents)].map(
                            ([name, image]) =>
                              typeof image !== 'string' && image ? (
                                <tr key={String(name)}>
                                  <td style={{ whiteSpace: 'nowrap' }}>{String(name)}</td>
                                  <td style={{ whiteSpace: 'nowrap' }}>
                                    <span className="chip mono">{image.tag}</span>
                                  </td>
                                  <td>
                                    <div className="row" style={{ flexWrap: 'nowrap', gap: 6 }}>
                                      <code>{image.repository}</code>
                                      <CopyButton value={`${image.repository}:${image.tag}`} label="复制镜像引用" />
                                    </div>
                                  </td>
                                </tr>
                              ) : null,
                          )}
                        </tbody>
                      </table>
                    </div>
                    {capabilities.length > 0 ? (
                      <dl
                        className="candidate-capabilities card-subtle kv-grid"
                        aria-label="已登记候选的能力"
                        style={{ padding: '14px 16px' }}
                      >
                        {capabilities.map(([key, version]) => (
                          <div key={key} className="field">
                            <dt className="field-label">{capabilityLabels[key] ?? key.slice(0, -'Version'.length)}</dt>
                            <dd className="field-value mono">{version}</dd>
                          </div>
                        ))}
                      </dl>
                    ) : null}
                  </>
                ) : !candidate.error ? (
                  <EmptyState icon="layers" compact>
                    <h3>尚未登记运行组合</h3>
                    <button type="button" className="btn btn-primary" onClick={() => setEditingCandidate(true)}>
                      <Icon name="plus" size={14} /> 登记候选
                    </button>
                  </EmptyState>
                ) : null}
              </div>
            </SectionCard>

            <SectionCard title="临时执行镜像">
              <div className="stack">
                <ErrorBanner error={images.error} />
                {images.isPending ? (
                  <Loading />
                ) : executionImages.length ? (
                  <div className="table-wrap">
                    <table className="table">
                      <thead>
                        <tr>
                          <th>框架</th>
                          <th>版本</th>
                          <th>镜像仓库</th>
                          <th className="col-actions" aria-label="操作" />
                        </tr>
                      </thead>
                      <tbody>
                        {executionImages.map((image) => (
                          <tr key={image.framework}>
                            <td style={{ whiteSpace: 'nowrap' }}>{image.framework}</td>
                            <td style={{ whiteSpace: 'nowrap' }}>
                              {image.tag ? <span className="chip mono">{image.tag}</span> : <span className="muted">—</span>}
                            </td>
                            <td>
                              {image.repository ? (
                                <div className="row" style={{ flexWrap: 'nowrap', gap: 6 }}>
                                  <code>{image.repository}</code>
                                  <CopyButton value={`${image.repository}:${image.tag}`} label="复制镜像引用" />
                                </div>
                              ) : (
                                <span className="muted">—</span>
                              )}
                            </td>
                            <td className="col-actions">
                              <div className="row" style={{ flexWrap: 'nowrap', gap: 4 }}>
                                <button
                                  type="button"
                                  className="btn btn-ghost btn-small"
                                  onClick={() => setEditingImage(image)}
                                >
                                  <Icon name="edit" size={14} /> 编辑
                                </button>
                                <ActionButton
                                  label="删除"
                                  busyLabel="删除中…"
                                  icon="trash"
                                  tone="danger"
                                  busy={deletingFramework === image.framework}
                                  disabled={deletingFramework !== null}
                                  onClick={() => {
                                    setDeleteError(null);
                                    setConfirmDelete(image);
                                  }}
                                />
                              </div>
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                ) : !images.error ? (
                  <EmptyState icon="layers" compact>
                    <h3>尚未登记镜像</h3>
                    <button type="button" className="btn btn-primary" onClick={() => setEditingImage('new')}>
                      <Icon name="plus" size={14} /> 登记镜像
                    </button>
                  </EmptyState>
                ) : null}
                {legacyImages.length ? (
                  <Disclosure title={`历史镜像登记 · ${legacyImages.length}`} variant="inline">
                    <div className="stack-sm">
                      {legacyImages.map((image) => (
                        <div className="row" key={image.framework}>
                          <strong>{image.framework}</strong>
                          <span className="mono">
                            {image.repository}:{image.tag}
                          </span>
                          <CopyButton value={`${image.repository}:${image.tag}`} label="复制镜像引用" />
                        </div>
                      ))}
                    </div>
                  </Disclosure>
                ) : null}
              </div>
            </SectionCard>

            {editingCandidate ? (
              <CandidateEditor
                initial={candidate.data ?? undefined}
                onClose={() => setEditingCandidate(false)}
                onSaved={() => {
                  setEditingCandidate(false);
                  setNotice('候选组合已登记');
                  void client.invalidateQueries({ queryKey: queryKeys.runtimeAssets.resident() });
                }}
              />
            ) : null}
            {editingImage ? (
              <ImageEditor
                initial={editingImage === 'new' ? undefined : editingImage}
                onClose={() => setEditingImage(null)}
                onSaved={() => {
                  setEditingImage(null);
                  setNotice('镜像已保存');
                  void client.invalidateQueries({ queryKey: ['framework-images'] });
                }}
              />
            ) : null}
            {confirmDelete !== null ? (
              <ConfirmDialog
                title={`删除 ${confirmDelete.framework} 镜像映射？`}
                description="删除后将移除该框架的临时执行镜像映射，新建临时执行任务将无法使用此镜像，直至重新登记。"
                tone="danger"
                confirmLabel="确认删除"
                busyLabel="删除中…"
                busy={deletingFramework === confirmDelete.framework}
                error={deleteError}
                onConfirm={() => handleDeleteImage(confirmDelete)}
                onCancel={() => {
                  if (deletingFramework === null) {
                    setConfirmDelete(null);
                    setDeleteError(null);
                  }
                }}
              />
            ) : null}
          </div>
        ) : (
          <ExecutionEnvironments embedded />
        )}
      </div>
    </PageShell>
  );
}

function CandidateEditor({
  initial,
  onClose,
  onSaved,
}: {
  initial?: Schemas['ResidentCombination'];
  onClose: () => void;
  onSaved: () => void;
}) {
  const [initialManifest] = useState(() => (initial ? JSON.stringify(initial, null, 2) : ''));
  const [manifest, setManifest] = useState(initialManifest);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const dirty = manifest !== initialManifest;
  const dismiss = () => {
    if (!busy) onClose();
  };

  return (
    <Dialog title="登记常驻候选" onDismiss={dismiss} dismissDisabled={busy} wide>
      <form
        className="stack"
        onSubmit={async (event) => {
          event.preventDefault();
          if (busy || !dirty || !manifest.trim()) return;
          setBusy(true);
          setError(null);
          try {
            await registerResidentCandidate(JSON.parse(manifest));
            onSaved();
          } catch (err) {
            setError(err);
          } finally {
            setBusy(false);
          }
        }}
      >
        <fieldset
          className="stack"
          disabled={busy}
          style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
        >
          <FormField label="发布候选 JSON" htmlFor="candidate-manifest" hint="现有 Worker 需单独更新。">
            <textarea
              id="candidate-manifest"
              className="mono"
              required
              rows={16}
              spellCheck={false}
              value={manifest}
              onChange={(event) => setManifest(event.target.value)}
            />
          </FormField>
          <ErrorBanner error={error} />
          <div className="dialog-actions">
            <button className="btn" type="button" onClick={dismiss} disabled={busy}>
              取消
            </button>
            <button
              className="btn btn-primary"
              type="submit"
              disabled={busy || !dirty || !manifest.trim()}
            >
              {busy ? '登记中…' : '登记候选'}
            </button>
          </div>
        </fieldset>
      </form>
    </Dialog>
  );
}

function ImageEditor({
  initial,
  onClose,
  onSaved,
}: {
  initial?: Image;
  onClose: () => void;
  onSaved: () => void;
}) {
  const framework = initial?.framework ?? 'pi';
  const [repository, setRepository] = useState(initial?.repository ?? '');
  const [tag, setTag] = useState(initial?.tag ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const dismiss = () => {
    if (!busy) onClose();
  };

  return (
    <Dialog title={initial ? '编辑镜像登记' : '登记 Pi 执行镜像'} onDismiss={dismiss} dismissDisabled={busy}>
      <form
        className="stack"
        onSubmit={async (event) => {
          event.preventDefault();
          setBusy(true);
          setError(null);
          try {
            await apiSend(
              initial ? `/v1/framework-images/${encodeURIComponent(framework)}` : '/v1/framework-images',
              initial ? 'PUT' : 'POST',
              initial ? { repository, tag } : { framework, repository, tag },
            );
            onSaved();
          } catch (err) {
            setError(err);
          } finally {
            setBusy(false);
          }
        }}
      >
        <fieldset
          className="stack"
          disabled={busy}
          style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
        >
          <FormField label="框架" htmlFor="image-framework">
            <input
              id="image-framework"
              value={framework}
              required
              disabled
              pattern="[a-z][a-z0-9-]{0,62}"
            />
          </FormField>
          <FormField label="镜像仓库" htmlFor="image-repository">
            <input
              id="image-repository"
              className="mono"
              value={repository}
              onChange={(event) => setRepository(event.target.value)}
              required
            />
          </FormField>
          <FormField label="版本" htmlFor="image-tag">
            <input
              id="image-tag"
              className="mono"
              value={tag}
              onChange={(event) => setTag(event.target.value)}
              pattern="baseline-v[0-9]+\.[0-9]+"
              required
            />
          </FormField>
          <ErrorBanner error={error} />
          <div className="dialog-actions">
            <button type="button" className="btn" onClick={dismiss} disabled={busy}>
              取消
            </button>
            <button type="submit" className="btn btn-primary" disabled={busy}>
              {busy ? '保存中…' : '保存'}
            </button>
          </div>
        </fieldset>
      </form>
    </Dialog>
  );
}
