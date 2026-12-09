import { useEffect, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useSearchParams } from 'react-router-dom';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';
import { CopyButton, Dialog, EmptyState, ErrorBanner, Icon, InfoBanner, Loading, StatusBadge, useEditorDismiss } from '../../shared/ui';

export default function ExecutionEnvironments() {
  const client = useQueryClient();
  const [params, setParams] = useSearchParams();
  const selected = params.get('name') ?? '';
  const panel = useRef<HTMLElement>(null);
  useEffect(() => { if (selected) panel.current?.scrollIntoView?.({ block: 'nearest' }); }, [selected]);
  const [search, setSearch] = useState('');
  const [editor, setEditor] = useState<Schemas['Environment'] | 'new' | null>(null);
  const [feedback, setFeedback] = useState<{ name: string; message?: string; error?: unknown } | null>(null);
  const [admitting, setAdmitting] = useState<string | null>(null);
  const environments = useQuery({
    queryKey: ['execution-environments'],
    queryFn: async () => readJson<Schemas['EnvironmentList']>(await authedFetch('/v1/environments')),
  });
  const detail = useQuery({
    queryKey: ['execution-environment', selected],
    enabled: !!selected,
    queryFn: async () =>
      readJson<Schemas['EnvironmentView']>(
        await authedFetch(`/v1/environments/${encodeURIComponent(selected)}`),
      ),
  });
  const items = environments.data?.items.filter(
    (item) =>
      !search.trim() ||
      item.name.toLowerCase().includes(search.trim().toLowerCase()) ||
      item.image.toLowerCase().includes(search.trim().toLowerCase()),
  );
  return (
    <div className="page">
      <div className="page-head">
        <h1>任务环境</h1>
        {environments.data?.items.length !== 0 ? (
          <button className="btn btn-primary" onClick={() => setEditor('new')}>
            <Icon name="plus" /> 登记环境
          </button>
        ) : null}
      </div>
      <ErrorBanner error={environments.error} />
      <div className="toolbar">
        <div className="search-field">
          <Icon name="search" />
          <input
            aria-label="搜索任务环境"
            placeholder="搜索名称或镜像"
            value={search}
            onChange={(event) => setSearch(event.target.value)}
          />
        </div>
        <button
          className="btn btn-ghost btn-icon-only btn-refresh"
          aria-label="刷新任务环境"
          title="刷新任务环境"
          onClick={() => void environments.refetch()}
          disabled={environments.isFetching}
        >
          <Icon name="refresh" size={14} className={environments.isFetching ? 'spin' : undefined} />
        </button>
      </div>
      {environments.isPending ? (
        <Loading />
      ) : items?.length ? (
          <div className="table-scroll">
            <table className="table">
              <thead>
                <tr>
                  <th>名称</th>
                  <th>镜像</th>
                  <th>更新时间</th>
                  <th aria-label="操作" />
                </tr>
              </thead>
              <tbody>
                {items.map((item) => (
                  <tr key={item.name} aria-current={selected === item.name || undefined}>
                    <td>
                      <button className="btn btn-ghost" onClick={() => setParams({ name: item.name })}>
                        {item.name}
                      </button>
                    </td>
                    <td>
                      <span title={item.image}>{item.image}</span>
                      <CopyButton value={item.image} />
                    </td>
                    <td className="muted">{new Date(item.updatedAt).toLocaleString()}</td>
                    <td className="table-actions">
                      <button className="btn btn-small btn-ghost" onClick={() => setEditor(item)}>
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
      ) : !environments.error ? (
        <EmptyState icon={search ? 'search' : 'terminal'}>
          <strong>{search ? '没有匹配的环境' : '尚未登记任务环境'}</strong>
          {search ? (
            <button className="btn btn-small" onClick={() => setSearch('')}>
              清空搜索
            </button>
          ) : (
            <button className="btn btn-primary" onClick={() => setEditor('new')}>
              <Icon name="plus" /> 登记环境
            </button>
          )}
        </EmptyState>
      ) : null}
      {selected ? (
        <section className="settings-section" ref={panel}>
          <div className="section-head">
            <h3>{selected} · 准入结果</h3>
            <div className="row">
              <button
                className="btn"
                disabled={admitting !== null || !detail.data}
                onClick={async () => {
                  setAdmitting(selected);
                  setFeedback(null);
                  try {
                    const view = await readJson<Schemas['EnvironmentView']>(
                      await authedFetch(`/v1/environments/${encodeURIComponent(selected)}/admission`, {
                        method: 'POST',
                      }),
                    );
                    client.setQueryData(['execution-environment', selected], view);
                    setFeedback({ name: selected, message: '准入已完成' });
                  } catch (error) {
                    setFeedback({ name: selected, error });
                    void client.invalidateQueries({ queryKey: ['execution-environment', selected] });
                  } finally {
                    setAdmitting(null);
                  }
                }}
              >
                <Icon name="refresh" />
                {admitting === selected ? '准入中…' : '重新准入'}
              </button>
              <button
                className="btn btn-ghost btn-icon-only"
                aria-label="关闭准入详情"
                onClick={() => setParams({})}
              >
                <Icon name="x" />
              </button>
            </div>
          </div>
          {feedback?.name === selected && (feedback.message ? <InfoBanner title={feedback.message} /> : <ErrorBanner error={feedback.error} />)}
          <ErrorBanner error={detail.error} />
          {detail.isPending ? (
            <Loading />
          ) : detail.data ? (
            <>
              <div className="table-scroll">
                <table className="table">
                  <thead>
                    <tr>
                      <th>运行时镜像</th>
                      <th>结果</th>
                      <th>检查时间</th>
                      <th>原因</th>
                    </tr>
                  </thead>
                  <tbody>
                    {detail.data.admissions.map((admission) => (
                      <tr key={admission.runtimeImage}>
                        <td>{admission.runtimeImage}</td>
                        <td>
                          <StatusBadge value={admission.passed ? 'succeeded' : 'failed'} />
                        </td>
                        <td>{new Date(admission.checkedAt).toLocaleString()}</td>
                        <td>{admission.reason || '—'}</td>
                      </tr>
                    ))}
                    {!detail.data.admissions.length ? (
                      <tr>
                        <td colSpan={4} className="muted">
                          暂无准入记录
                        </td>
                      </tr>
                    ) : null}
                  </tbody>
                </table>
              </div>
              {detail.data.dependencies.length ? (
                <details>
                  <summary>依赖映射</summary>
                  {detail.data.dependencies.map((mapping) => (
                    <p key={mapping.to}>
                      <code>{mapping.from}</code> → <code>{mapping.to}</code>
                    </p>
                  ))}
                </details>
              ) : null}
            </>
          ) : null}
        </section>
      ) : null}
      {editor ? (
        <EnvironmentEditor
          initial={editor === 'new' ? undefined : editor}
          onClose={() => setEditor(null)}
          onSaved={(view) => {
            setEditor(null);
            setParams({ name: view.name });
            setFeedback({ name: view.name, message: '环境已登记并通过准入' });
            client.setQueryData(['execution-environment', view.name], view);
            void client.invalidateQueries({ queryKey: ['execution-environments'] });
          }}
        />
      ) : null}
    </div>
  );
}
function EnvironmentEditor({
  initial,
  onClose,
  onSaved,
}: {
  initial?: Schemas['Environment'];
  onClose: () => void;
  onSaved: (view: Schemas['EnvironmentView']) => void;
}) {
  const [name, setName] = useState(initial?.name ?? '');
  const [image, setImage] = useState(initial?.image ?? '');
  const [dependencies, setDependencies] = useState(initial?.dependencies ?? []);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const originalDependencies = initial?.dependencies ?? [];
  const dirty = name !== (initial?.name ?? '') || image !== (initial?.image ?? '') ||
    dependencies.length !== originalDependencies.length || dependencies.some((item, index) =>
      item.from !== originalDependencies[index]?.from || item.to !== originalDependencies[index]?.to);
  const { dismiss, protection } = useEditorDismiss(dirty, busy, onClose);
  return (
    <Dialog title={initial ? '编辑任务环境' : '登记任务环境'} onDismiss={dismiss} dismissDisabled={busy} wide>
      {protection}
      <form
        className="stack"
        onSubmit={async (event) => {
          event.preventDefault();
          if (busy) return;
          setBusy(true);
          setError(null);
          try {
            const view = await readJson<Schemas['EnvironmentView']>(
              await authedFetch(`/v1/environments/${encodeURIComponent(name)}`, {
                method: 'PUT',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ image, dependencies } satisfies Schemas['EnvironmentRequest']),
              }),
            );
            onSaved(view);
          } catch (error) {
            setError(error);
          } finally {
            setBusy(false);
          }
        }}
      >
        <fieldset className="form-fields" disabled={busy}>
        <div className="form-grid">
          <label className="form-field">
            名称
            <input
              value={name}
              onChange={(event) => setName(event.target.value)}
              required
              disabled={!!initial}
              pattern="[a-z][a-z0-9-]{0,62}"
            />
          </label>
          <label className="form-field">
            镜像 digest
            <input
              value={image}
              onChange={(event) => setImage(event.target.value)}
              placeholder="registry/repository@sha256:…"
              required
            />
          </label>
        </div>
        <div className="section-head">
          <h3>依赖映射</h3>
          <button
            className="btn btn-small"
            type="button"
            onClick={() => setDependencies([...dependencies, { from: '', to: '' }])}
          >
            <Icon name="plus" />
            添加
          </button>
        </div>
        {dependencies.map((mapping, index) => (
          <div className="row" key={index}>
            <label className="form-field" style={{ flex: 1 }}>
              镜像内绝对路径
              <input
                required
                value={mapping.from}
                onChange={(event) =>
                  setDependencies(
                    dependencies.map((item, i) =>
                      i === index ? { ...item, from: event.target.value } : item,
                    ),
                  )
                }
              />
            </label>
            <label className="form-field" style={{ flex: 1 }}>
              工作区相对路径
              <input
                required
                value={mapping.to}
                onChange={(event) =>
                  setDependencies(
                    dependencies.map((item, i) => (i === index ? { ...item, to: event.target.value } : item)),
                  )
                }
              />
            </label>
            <button
              className="btn btn-ghost btn-icon-only"
              type="button"
              aria-label={`移除映射 ${index + 1}`}
              onClick={() => setDependencies(dependencies.filter((_, i) => i !== index))}
            >
              <Icon name="x" />
            </button>
          </div>
        ))}
        <p className="muted">
          <small>保存会执行准入检查；未通过时不替换现有环境。</small>
        </p>
        <ErrorBanner error={error} />
        <div className="dialog-actions">
          <button className="btn" type="button" onClick={dismiss} disabled={busy}>
            取消
          </button>
          <button className="btn btn-primary" type="submit" disabled={busy}>
            {busy ? '检查中…' : '保存并准入'}
          </button>
        </div>
        </fieldset>
      </form>
    </Dialog>
  );
}
