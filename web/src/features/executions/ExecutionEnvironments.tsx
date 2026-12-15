import { useEffect, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useSearchParams } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';
import { StatusBadge } from '@/components/Badge';
import { ActionButton, CopyButton } from '@/components/Button';
import { ErrorBanner, InfoBanner, useToast } from '@/components/Feedback';
import { FormField, SearchInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Disclosure, EmptyState, Loading, PageHeader, PageShell, SectionCard } from '@/components/Layout';
import { Dialog, useEditorDismiss } from '@/components/Overlay';

export default function ExecutionEnvironments({ embedded = false }: { embedded?: boolean } = {}) {
  const client = useQueryClient();
  const toast = useToast();
  const [params, setParams] = useSearchParams();
  const selected = params.get('name') ?? '';
  const panel = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (selected) panel.current?.scrollIntoView?.({ block: 'nearest' });
  }, [selected]);
  const [search, setSearch] = useState('');
  const [editor, setEditor] = useState<Schemas['Environment'] | 'new' | null>(null);
  const [feedback, setFeedback] = useState<{ name: string; message?: string; error?: unknown } | null>(null);
  const [admitting, setAdmitting] = useState<string | null>(null);

  function selectEnvironment(name: string | null) {
    const next = new URLSearchParams(params);
    if (name) next.set('name', name);
    else next.delete('name');
    setParams(next, { replace: true });
  }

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

  const registerButton =
    environments.data?.items.length !== 0 ? (
      <button
        type="button"
        className={embedded ? 'btn btn-primary btn-small' : 'btn btn-primary'}
        onClick={() => setEditor('new')}
      >
        <Icon name="plus" size={14} /> 登记环境
      </button>
    ) : null;

  const content = (
    <>
      <ErrorBanner error={environments.error} />

      <div className="page-toolbar">
        <div className="toolbar-group">
          <SearchInput
            value={search}
            onChange={setSearch}
            placeholder="搜索名称或镜像"
            ariaLabel="搜索任务环境"
          />
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-refresh"
            aria-label="刷新任务环境"
            title="刷新任务环境"
            onClick={() => void environments.refetch()}
            disabled={environments.isFetching}
          >
            <Icon name="refresh" size={14} className={environments.isFetching ? 'spin' : undefined} />
          </button>
        </div>
        {embedded && registerButton ? (
          <div className="toolbar-group" style={{ marginLeft: 'auto' }}>
            {registerButton}
          </div>
        ) : null}
      </div>

      {environments.isPending ? (
        <Loading />
      ) : items?.length ? (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>镜像</th>
                <th>更新时间</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {items.map((item) => (
                <tr
                  key={item.name}
                  aria-current={selected === item.name || undefined}
                  style={selected === item.name ? { background: 'var(--signal-soft)' } : undefined}
                >
                  <td style={{ whiteSpace: 'nowrap' }}>
                    <button
                      type="button"
                      className="btn btn-ghost btn-small"
                      style={{ fontWeight: 600, paddingInline: 8 }}
                      onClick={() => selectEnvironment(item.name)}
                    >
                      {item.name}
                    </button>
                  </td>
                  <td style={{ maxWidth: 420 }}>
                    <div className="row" style={{ flexWrap: 'nowrap', gap: 6, minWidth: 0 }}>
                      <code
                        title={item.image}
                        style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', minWidth: 0 }}
                      >
                        {item.image}
                      </code>
                      <CopyButton value={item.image} label="复制镜像地址" />
                    </div>
                  </td>
                  <td className="muted" style={{ whiteSpace: 'nowrap' }}>
                    {new Date(item.updatedAt).toLocaleString()}
                  </td>
                  <td className="col-actions">
                    <button
                      type="button"
                      className="btn btn-small btn-ghost"
                      onClick={() => setEditor(item)}
                    >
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
          <h3>{search ? '没有匹配的环境' : '尚未登记任务环境'}</h3>
          {search ? (
            <button type="button" className="btn btn-small" onClick={() => setSearch('')}>
              清空搜索
            </button>
          ) : (
            <button type="button" className="btn btn-primary" onClick={() => setEditor('new')}>
              <Icon name="plus" size={14} /> 登记环境
            </button>
          )}
        </EmptyState>
      ) : null}

      {selected ? (
        <div ref={panel}>
          <SectionCard
            title={`${selected} · 准入结果`}
            actions={
              <>
                <ActionButton
                  label="重新准入"
                  busyLabel="准入中…"
                  icon="refresh"
                  tone="primary"
                  variant="default"
                  disabled={admitting !== null || !detail.data}
                  busy={admitting === selected}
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
                      toast.success(`${selected} 准入已完成`);
                      setFeedback({ name: selected, message: '准入已完成' });
                    } catch (err) {
                      setFeedback({ name: selected, error: err });
                      void client.invalidateQueries({ queryKey: ['execution-environment', selected] });
                    } finally {
                      setAdmitting(null);
                    }
                  }}
                />
                <button
                  type="button"
                  className="btn btn-ghost btn-icon-only btn-small"
                  aria-label="关闭准入详情"
                  onClick={() => selectEnvironment(null)}
                >
                  <Icon name="x" size={15} />
                </button>
              </>
            }
          >
            <div className="stack">
              {feedback?.name === selected
                ? feedback.message
                  ? <InfoBanner title={feedback.message} />
                  : <ErrorBanner error={feedback.error} />
                : null}
              <ErrorBanner error={detail.error} />
              {detail.isPending ? (
                <Loading />
              ) : detail.data ? (
                <>
                  {detail.data.admissions.length > 0 ? (
                    <div className="table-wrap">
                      <table className="table">
                        <thead>
                          <tr>
                            <th>运行时镜像</th>
                            <th style={{ whiteSpace: 'nowrap' }}>结果</th>
                            <th style={{ whiteSpace: 'nowrap' }}>检查时间</th>
                            <th>原因</th>
                          </tr>
                        </thead>
                        <tbody>
                          {detail.data.admissions
                            .slice()
                            .sort((a, b) => Number(a.passed) - Number(b.passed))
                            .map((admission) => (
                              <tr key={admission.runtimeImage}>
                                <td className="mono">{admission.runtimeImage}</td>
                                <td
                                  style={{ whiteSpace: 'nowrap' }}
                                  title={admission.passed ? '准入通过' : '准入未通过'}
                                >
                                  <StatusBadge value={admission.passed ? 'ok' : 'failed'} />
                                </td>
                                <td className="muted" style={{ whiteSpace: 'nowrap' }}>
                                  {new Date(admission.checkedAt).toLocaleString()}
                                </td>
                                <td>{admission.reason || '—'}</td>
                              </tr>
                            ))}
                        </tbody>
                      </table>
                    </div>
                  ) : (
                    <p className="muted">暂无准入记录</p>
                  )}
                  {detail.data.dependencies.length ? (
                    <Disclosure title={`依赖映射 · ${detail.data.dependencies.length}`} variant="inline">
                      <div className="stack-sm">
                        {detail.data.dependencies.map((mapping) => (
                          <p key={mapping.to}>
                            <code>{mapping.from}</code> → <code>{mapping.to}</code>
                          </p>
                        ))}
                      </div>
                    </Disclosure>
                  ) : null}
                </>
              ) : null}
            </div>
          </SectionCard>
        </div>
      ) : null}

      {editor ? (
        <EnvironmentEditor
          initial={editor === 'new' ? undefined : editor}
          onClose={() => setEditor(null)}
          onSaved={(view) => {
            setEditor(null);
            selectEnvironment(view.name);
            toast.success(`${view.name} 已登记并通过准入`);
            setFeedback({ name: view.name, message: '环境已登记并通过准入' });
            client.setQueryData(['execution-environment', view.name], view);
            void client.invalidateQueries({ queryKey: ['execution-environments'] });
          }}
        />
      ) : null}
    </>
  );

  if (embedded) {
    return <div className="stack">{content}</div>;
  }

  return (
    <PageShell>
      <PageHeader title="任务环境" actions={registerButton} />
      {content}
    </PageShell>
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
  const dirty =
    name !== (initial?.name ?? '') ||
    image !== (initial?.image ?? '') ||
    dependencies.length !== originalDependencies.length ||
    dependencies.some(
      (item, index) =>
        item.from !== originalDependencies[index]?.from || item.to !== originalDependencies[index]?.to,
    );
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
          <div
            style={{
              display: 'grid',
              gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))',
              gap: 'var(--space-4)',
            }}
          >
            <FormField label="名称" htmlFor="exec-env-name">
              <input
                id="exec-env-name"
                value={name}
                onChange={(event) => setName(event.target.value)}
                required
                disabled={!!initial}
                pattern="[a-z][a-z0-9-]{0,62}"
              />
            </FormField>
            <FormField label="镜像 digest" htmlFor="exec-env-image">
              <input
                id="exec-env-image"
                className="mono"
                value={image}
                onChange={(event) => setImage(event.target.value)}
                placeholder="registry/repository@sha256:…"
                required
              />
            </FormField>
          </div>
          <div className="section-head">
            <h3 className="card-title">依赖映射</h3>
            <button
              className="btn btn-small"
              type="button"
              onClick={() => setDependencies([...dependencies, { from: '', to: '' }])}
            >
              <Icon name="plus" size={14} />
              添加
            </button>
          </div>
          {dependencies.map((mapping, index) => (
            <div className="row" key={index} style={{ alignItems: 'flex-end' }}>
              <div style={{ flex: 1, minWidth: 180 }}>
                <FormField label="镜像内绝对路径" htmlFor={`exec-env-dep-from-${index}`}>
                  <input
                    id={`exec-env-dep-from-${index}`}
                    className="mono"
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
                </FormField>
              </div>
              <div style={{ flex: 1, minWidth: 180 }}>
                <FormField label="工作区相对路径" htmlFor={`exec-env-dep-to-${index}`}>
                  <input
                    id={`exec-env-dep-to-${index}`}
                    className="mono"
                    required
                    value={mapping.to}
                    onChange={(event) =>
                      setDependencies(
                        dependencies.map((item, i) =>
                          i === index ? { ...item, to: event.target.value } : item,
                        ),
                      )
                    }
                  />
                </FormField>
              </div>
              <button
                className="btn btn-ghost btn-icon-only"
                type="button"
                aria-label={`移除映射 ${index + 1}`}
                onClick={() => setDependencies(dependencies.filter((_, i) => i !== index))}
              >
                <Icon name="x" size={15} />
              </button>
            </div>
          ))}
          <p className="form-hint">保存会执行准入检查；未通过时不替换现有环境。</p>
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
