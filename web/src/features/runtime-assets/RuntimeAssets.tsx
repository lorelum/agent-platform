import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, expectNoContent, readJson } from '../../api/client';
import { getResidentCandidate, registerResidentCandidate } from './api';
import {
  CopyButton,
  Dialog,
  EmptyState,
  ErrorBanner,
  Icon,
  InfoBanner,
  Loading,
  useEditorDismiss,
} from '../../shared/ui';

type Image = Schemas['FrameworkImage'];
export default function RuntimeAssets() {
  const client = useQueryClient();
  const candidate = useQuery({
    queryKey: ['resident-candidate'],
    queryFn: async () => {
      try {
        return await getResidentCandidate();
      } catch (error) {
        if (error instanceof ApiError && error.status === 404) return null;
        throw error;
      }
    },
  });
  const images = useQuery({
    queryKey: ['framework-images'],
    queryFn: async () => readJson<Schemas['FrameworkImageList']>(await authedFetch('/v1/framework-images')),
  });
  const executionImages = images.data?.items.filter((image) => image.framework === 'pi') ?? [];
  const legacyImages = images.data?.items.filter((image) => image.framework !== 'pi') ?? [];
  const [editingCandidate, setEditingCandidate] = useState(false);
  const [editingImage, setEditingImage] = useState<Image | 'new' | null>(null);
  const [deleting, setDeleting] = useState<Image | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState('');
  return (
    <div className="page">
      <div className="page-head">
        <h1>运行资产</h1>
        <button
          className="btn btn-ghost btn-icon-only btn-refresh"
          aria-label="刷新运行资产"
          title="刷新运行资产"
          disabled={candidate.isFetching || images.isFetching}
          onClick={() => {
            void candidate.refetch();
            void images.refetch();
          }}
        >
          <Icon name="refresh" size={14} className={candidate.isFetching || images.isFetching ? 'spin' : undefined} />
        </button>
      </div>
      <ErrorBanner error={error} />
      {notice ? <InfoBanner title={notice} /> : null}
      <section className="settings-section">
        <div className="section-head">
          <h3>常驻运行组合</h3>
          {candidate.data || !candidate.isSuccess ? (
            <button className="btn btn-primary" onClick={() => setEditingCandidate(true)}>
              <Icon name="edit" /> 登记候选
            </button>
          ) : null}
        </div>
        <ErrorBanner error={candidate.error} />
        {candidate.isPending ? (
          <Loading />
        ) : candidate.data ? (
          <div className="table-scroll">
            <table className="table">
              <thead>
                <tr>
                  <th>组件</th>
                  <th>镜像</th>
                  <th>版本</th>
                </tr>
              </thead>
              <tbody>
                {[['公共基座', candidate.data.base], ...Object.entries(candidate.data.agents)].map(
                  ([name, image]) =>
                    typeof image !== 'string' && image ? (
                      <tr key={String(name)}>
                        <td>{String(name)}</td>
                        <td>
                          {image.repository}
                          <CopyButton value={`${image.repository}:${image.tag}`} label="复制镜像引用" />
                        </td>
                        <td>{image.tag}</td>
                      </tr>
                    ) : null,
                )}
              </tbody>
            </table>
          </div>
        ) : !candidate.error ? (
          <EmptyState icon="layers">
            <strong>尚未登记运行组合</strong>
            <p>登记候选组合，供常驻环境创建或显式更新时选择。</p>
            <button className="btn btn-primary" onClick={() => setEditingCandidate(true)}>
              <Icon name="plus" /> 登记候选
            </button>
          </EmptyState>
        ) : null}
      </section>
      <section className="settings-section">
        <div className="section-head">
          <h3>临时执行镜像</h3>
          {executionImages.length !== 0 ? (
            <button className="btn" onClick={() => setEditingImage('new')}>
              <Icon name="plus" /> 登记镜像
            </button>
          ) : null}
        </div>
        <ErrorBanner error={images.error} />
        {images.isPending ? (
          <Loading />
        ) : executionImages.length ? (
          <div className="table-scroll">
            <table className="table">
              <thead>
                <tr>
                  <th>框架</th>
                  <th>镜像</th>
                  <th>版本</th>
                  <th aria-label="操作" />
                </tr>
              </thead>
              <tbody>
                {executionImages.map((image) => (
                  <tr key={image.framework}>
                    <td className="strong">{image.framework}</td>
                    <td>
                      {image.repository}
                      <CopyButton value={`${image.repository}:${image.tag}`} />
                    </td>
                    <td>{image.tag}</td>
                    <td className="table-actions">
                      <button className="btn btn-ghost btn-small" onClick={() => setEditingImage(image)}>
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <button
                        className="btn btn-ghost btn-small"
                        onClick={() => {
                          setError(null);
                          setDeleting(image);
                        }}
                      >
                        <Icon name="trash" size={14} /> 删除
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : !images.error ? (
          <EmptyState icon="layers">
            <strong>尚未登记镜像</strong>
            <p>添加临时执行可用的镜像，在任务中按需使用。</p>
            <button className="btn btn-primary" onClick={() => setEditingImage('new')}>
              <Icon name="plus" /> 登记镜像
            </button>
          </EmptyState>
        ) : null}
        {legacyImages.length ? (
          <details className="legacy-images">
            <summary>历史镜像登记 · {legacyImages.length}</summary>
            <p className="muted">这些记录不用于当前临时执行；常驻环境使用上方完整运行组合。未删除历史数据。</p>
            {legacyImages.map((image) => (
              <div className="row" key={image.framework}>
                <strong>{image.framework}</strong>
                <span className="mono">{image.repository}:{image.tag}</span>
                <CopyButton value={`${image.repository}:${image.tag}`} />
                <button className="btn btn-ghost btn-small" onClick={() => setEditingImage(image)}><Icon name="edit" size={14} /> 编辑</button>
                <button className="btn btn-ghost btn-small" onClick={() => { setError(null); setDeleting(image); }}><Icon name="trash" size={14} /> 删除</button>
              </div>
            ))}
          </details>
        ) : null}
      </section>
      {editingCandidate ? (
        <CandidateEditor
          initial={candidate.data ?? undefined}
          onClose={() => setEditingCandidate(false)}
          onSaved={() => {
            setEditingCandidate(false);
            setNotice('候选组合已登记');
            void client.invalidateQueries({ queryKey: ['resident-candidate'] });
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
      {deleting ? (
        <Dialog
          title={`删除 ${deleting.framework} 镜像映射？`}
          onDismiss={() => setDeleting(null)}
          dismissDisabled={busy}
        >
          <p>已有引用时无法删除。</p>
          <ErrorBanner error={error} />
          <div className="dialog-actions">
            <button className="btn" onClick={() => setDeleting(null)} disabled={busy}>
              取消
            </button>
            <button
              className="btn btn-danger"
              disabled={busy}
              onClick={async () => {
                setBusy(true);
                setError(null);
                try {
                  await expectNoContent(
                    await authedFetch(`/v1/framework-images/${encodeURIComponent(deleting.framework)}`, {
                      method: 'DELETE',
                    }),
                  );
                  setDeleting(null);
                  void client.invalidateQueries({ queryKey: ['framework-images'] });
                } catch (error) {
                  setError(error);
                } finally {
                  setBusy(false);
                }
              }}
            >
              删除映射
            </button>
          </div>
        </Dialog>
      ) : null}
    </div>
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
  const [base, setBase] = useState(initial?.base ?? { repository: '', tag: '' });
  const [agents, setAgents] = useState(
    initial?.agents ?? { codex: { repository: '', tag: '' }, omp: { repository: '', tag: '' } },
  );
  const [verified, setVerified] = useState(false);
  const [managedGh, setManagedGh] = useState(initial?.ghVersion === '2.97.0');
  const [managedMCP, setManagedMCP] = useState(initial?.mcpVersion === '1');
  const [managedLark, setManagedLark] = useState(initial?.larkVersion === '1.0.99');
  const [busy, setBusy] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const { dismiss, protection } = useEditorDismiss(dirty, busy, onClose);
  return (
    <Dialog
      title="登记常驻候选"
      onDismiss={dismiss}
      dismissDisabled={busy}
      wide
    >
      {protection}
      <form
        className="stack"
        onChange={(event) => {
          setDirty(true);
          if (!(event.target instanceof HTMLInputElement && event.target.name === 'verified'))
            setVerified(false);
        }}
        onSubmit={async (event) => {
          event.preventDefault();
          if (busy || !verified) return;
          setBusy(true);
          setError(null);
          try {
            await registerResidentCandidate({ base, agents, ...(managedGh ? { ghVersion: '2.97.0' } : {}), ...(managedMCP ? { mcpVersion: '1' } : {}), ...(managedLark ? { larkVersion: '1.0.99' } : {}) });
            onSaved();
          } catch (error) {
            setError(error);
          } finally {
            setBusy(false);
          }
        }}
      >
        <fieldset className="form-fields" disabled={busy}>
        <h3>公共基座</h3>
        <div className="form-grid">
          <label className="form-field">
            镜像仓库
            <input
              required
              value={base.repository}
              onChange={(event) => setBase({ ...base, repository: event.target.value })}
            />
          </label>
          <label className="form-field">
            版本
            <input
              required
              pattern="baseline-v[0-9]+\.[0-9]+"
              value={base.tag}
              onChange={(event) => setBase({ ...base, tag: event.target.value })}
            />
          </label>
        </div>
        <label>
          <input type="checkbox" checked={managedGh} onChange={(event) => setManagedGh(event.target.checked)} />
          该完整组合已验证 gh 2.97.0、受管入口和整目录投影（不能仅勾选旧镜像冒充升级）
        </label>
        <label>
          <input type="checkbox" checked={managedMCP} onChange={(event) => setManagedMCP(event.target.checked)} />
          MCP 原生配置与 Secret 投影已验证
        </label>
        <label>
          <input type="checkbox" checked={managedLark} onChange={(event) => setManagedLark(event.target.checked)} />
          Lark CLI 1.0.99 与专用认证目录已验证
        </label>
        {(['codex', 'omp'] as const).map((agent) => (
          <section className="stack" key={agent}>
            <label>
              <input
                type="checkbox"
                checked={!!agents[agent]}
                onChange={(event) => {
                  const next = { ...agents };
                  if (event.target.checked) next[agent] = { repository: '', tag: '' };
                  else delete next[agent];
                  setAgents(next);
                }}
              />
              {agent === 'codex' ? 'Codex' : 'OMP'}
            </label>
            {agents[agent] ? (
              <div className="form-grid">
                <label className="form-field">
                  镜像仓库
                  <input
                    required
                    value={agents[agent].repository}
                    onChange={(event) =>
                      setAgents({
                        ...agents,
                        [agent]: { repository: event.target.value, tag: agents[agent]?.tag ?? '' },
                      })
                    }
                  />
                </label>
                <label className="form-field">
                  版本
                  <input
                    required
                    pattern="baseline-v[0-9]+\.[0-9]+"
                    value={agents[agent].tag}
                    onChange={(event) =>
                      setAgents({
                        ...agents,
                        [agent]: { repository: agents[agent]?.repository ?? '', tag: event.target.value },
                      })
                    }
                  />
                </label>
              </div>
            ) : null}
          </section>
        ))}
        <label>
          <input
            type="checkbox"
            checked={verified}
            name="verified"
            onChange={(event) => setVerified(event.target.checked)}
            required
          />
          所有镜像已发布，且此组合已通过实际冒烟。
        </label>
        <ErrorBanner error={error} />
        <div className="dialog-actions">
          <button
            className="btn"
            type="button"
            onClick={dismiss}
            disabled={busy}
          >
            取消
          </button>
          <button
            className="btn btn-primary"
            type="submit"
            disabled={busy || !verified || !Object.keys(agents).length}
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
  const dirty = repository !== (initial?.repository ?? '') || tag !== (initial?.tag ?? '');
  const { dismiss, protection } = useEditorDismiss(dirty, busy, onClose);
  return (
    <Dialog title={initial ? '编辑镜像登记' : '登记 Pi 执行镜像'} onDismiss={dismiss} dismissDisabled={busy}>
      {protection}
      <form
        className="stack"
        onSubmit={async (event) => {
          event.preventDefault();
          setBusy(true);
          setError(null);
          try {
            await readJson(
              await authedFetch(
                initial ? `/v1/framework-images/${encodeURIComponent(framework)}` : '/v1/framework-images',
                {
                  method: initial ? 'PUT' : 'POST',
                  headers: { 'Content-Type': 'application/json' },
                  body: JSON.stringify(initial ? { repository, tag } : { framework, repository, tag }),
                },
              ),
            );
            onSaved();
          } catch (error) {
            setError(error);
          } finally {
            setBusy(false);
          }
        }}
      >
        <fieldset className="form-fields" disabled={busy}>
        <label className="form-field">
          框架
          <input
            value={framework}
            required
            disabled
            pattern="[a-z][a-z0-9-]{0,62}"
          />
        </label>
        <label className="form-field">
          镜像仓库
          <input value={repository} onChange={(event) => setRepository(event.target.value)} required />
        </label>
        <label className="form-field">
          版本
          <input
            value={tag}
            onChange={(event) => setTag(event.target.value)}
            pattern="baseline-v[0-9]+\.[0-9]+"
            required
          />
        </label>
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
