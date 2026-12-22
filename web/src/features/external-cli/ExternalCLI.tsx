import { useEffect, useState, type ReactNode } from 'react';
import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { WorkerReferences } from '@/features/resources/WorkerReferences';
import { ApiError, isRecord, type Schemas } from '@/api/client';
import {
  cancelGitHubAuthorization,
  checkGitHubConfig,
  deleteGitHubConfig,
  getGitHubAuthorization,
  listGitHubConfigs,
  startGitHubAuthorization,
} from './api';
import { ActionButton, CopyButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Disclosure, EmptyState, Field, Loading, PageHeader, PageShell } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import LarkCLI from './LarkCLI';

const STATUS: Record<Schemas['GitHubAuthorization']['state'], string> = {
  starting: '正在发起',
  waiting: '等待网页授权',
  checking: '正在核验账号与权限',
  saving: '正在保存凭据',
  succeeded: '凭据已保存',
  failed: '授权失败',
  cancelled: '已取消',
  expired: '已过期',
  unconfirmed: '保存未确认',
};

function active(state: Schemas['GitHubAuthorization']['state']) {
  return state === 'starting' || state === 'waiting' || state === 'checking' || state === 'saving';
}

function authBadgeClass(state?: Schemas['GitHubAuthorization']['state']) {
  if (!state || state === 'unconfirmed') return 'badge badge-warn';
  if (state === 'succeeded') return 'badge badge-ok';
  if (state === 'failed' || state === 'expired') return 'badge badge-error';
  if (state === 'cancelled') return 'badge badge-neutral';
  return 'badge badge-info';
}

function invalidateGitHubDetails(client: QueryClient, configId: string) {
  return client.invalidateQueries({
    queryKey: ['environment'],
    predicate: ({ state }) => isRecord(state.data) && isRecord(state.data.github) && state.data.github.id === configId,
  });
}

function AccountCheckButton({ disabled, onCheck }: { disabled: boolean; onCheck: () => Promise<boolean> }) {
  const [state, setState] = useState<'idle' | 'checking' | 'succeeded' | 'failed'>('idle');
  useEffect(() => {
    if (state !== 'succeeded' && state !== 'failed') return;
    const timer = window.setTimeout(() => setState('idle'), 2000);
    return () => window.clearTimeout(timer);
  }, [state]);
  const icon =
    state === 'checking'
      ? 'spinner'
      : state === 'succeeded'
        ? 'check-circle'
        : state === 'failed'
          ? 'alert'
          : 'user';
  return (
    <button
      type="button"
      className="btn btn-small"
      data-state={state}
      aria-live="polite"
      aria-busy={state === 'checking'}
      disabled={disabled || state === 'checking'}
      onClick={async () => {
        setState('checking');
        setState((await onCheck()) ? 'succeeded' : 'failed');
      }}
    >
      <Icon name={icon} size={14} className={state === 'checking' ? 'spin' : undefined} />
      {state === 'checking'
        ? '检查中…'
        : state === 'succeeded'
          ? '检查成功'
          : state === 'failed'
            ? '检查失败'
            : '检查账号'}
    </button>
  );
}

export default function ExternalCLI() {
  const [tab, setTab] = useState<'github' | 'lark'>('github');
  const renderHeader = (action: ReactNode) => (
    <>
      <PageHeader
        title="外部 CLI"
        subtitle="管理常驻环境内可用的 GitHub 与飞书/Lark 账号授权，用于仓库协作和消息工具集成。"
        actions={action}
      />
      <nav className="tabs" aria-label="外部 CLI">
        <button
          type="button"
          className={`tab${tab === 'github' ? ' active' : ''}`}
          aria-current={tab === 'github' ? 'page' : undefined}
          onClick={() => setTab('github')}
        >
          GitHub CLI
        </button>
        <button
          type="button"
          className={`tab${tab === 'lark' ? ' active' : ''}`}
          aria-current={tab === 'lark' ? 'page' : undefined}
          onClick={() => setTab('lark')}
        >
          Lark CLI
        </button>
      </nav>
    </>
  );
  return (
    <PageShell>
      {tab === 'github' ? <GitHubCLI renderHeader={renderHeader} /> : <LarkCLI renderHeader={renderHeader} />}
    </PageShell>
  );
}

function GitHubCLI({ renderHeader }: { renderHeader: (action: ReactNode) => ReactNode }) {
  const client = useQueryClient();
  const configs = useQuery({ queryKey: ['github-configs'], queryFn: listGitHubConfigs });
  const [editing, setEditing] = useState<Schemas['GitHubConfig'] | 'new' | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [confirmDelete, setConfirmDelete] = useState<Schemas['GitHubConfig'] | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const toast = useToast();
  const empty = configs.isSuccess && configs.data.items.length === 0;

  async function handleDelete(config: Schemas['GitHubConfig']) {
    setDeletingId(config.id);
    setBusy(true);
    setDeleteError(null);
    try {
      await deleteGitHubConfig(config.id);
      setConfirmDelete(null);
      await configs.refetch();
      toast.success(`已删除 GitHub 配置「${config.name}」`);
    } catch (err) {
      setDeleteError(err);
    } finally {
      setBusy(false);
      setDeletingId(null);
    }
  }

  return (
    <>
      {renderHeader(null)}
      <section className="stack" aria-label="GitHub CLI">
        <ErrorBanner error={error ?? configs.error} />
        {configs.isPending ? (
          <Loading />
        ) : empty ? (
          <EmptyState icon="code">
            <h3>暂无 GitHub 配置</h3>
            <p>每个平台用户最多一份 GitHub 配置。创建环境使用此配置，之后保持固定绑定。</p>
            <button type="button" className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}>
              <Icon name="plus" size={15} />
              新建 GitHub 配置
            </button>
          </EmptyState>
        ) : configs.data?.items.length ? (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>命名配置</th>
                  <th>账号</th>
                  <th>凭据存储</th>
                  <th>引用环境</th>
                  <th className="col-actions">操作</th>
                </tr>
              </thead>
              <tbody>
                {configs.data.items.map((config) => (
                  <tr key={config.id}>
                    <td>
                      <div style={{ fontWeight: 'var(--weight-medium)' }}>{config.name}</div>
                      <div className="mono muted small">{config.id}</div>
                    </td>
                    <td>
                      <div>{config.login || '—'}</div>
                      <div className="muted small">{config.accountId ? `ID ${config.accountId}` : '未绑定'}</div>
                    </td>
                    <td>
                      <span className={`badge ${config.credentialAvailable ? 'badge-ok' : 'badge-warn'}`}>
                        <span className="badge-dot" aria-hidden="true" />
                        {config.credentialAvailable ? 'Secret 已保存' : '待授权'}
                      </span>
                    </td>
                    <td>
                      <WorkerReferences workers={config.workers} />
                    </td>
                    <td className="col-actions">
                      <div className="table-actions">
                        <AccountCheckButton
                          disabled={busy || !config.credentialAvailable}
                          onCheck={async () => {
                            setBusy(true);
                            setError(null);
                            try {
                              await checkGitHubConfig(config.id);
                              void invalidateGitHubDetails(client, config.id);
                              await configs.refetch();
                              return true;
                            } catch (err) {
                              setError(err);
                              return false;
                            } finally {
                              setBusy(false);
                            }
                          }}
                        />
                        <button type="button" className="btn btn-ghost btn-small" disabled={busy} onClick={() => setEditing(config)}>
                          <Icon name="edit" size={14} />
                          {config.credentialAvailable ? '重新授权' : '网页授权'}
                        </button>
                        <ActionButton
                          icon="trash"
                          label="删除"
                          busyLabel="删除中…"
                          ariaLabel={`删除 ${config.name}`}
                          disabled={busy || deletingId !== null || config.workers.length > 0}
                          busy={deletingId === config.id}
                          onClick={() => {
                            setDeleteError(null);
                            setConfirmDelete(config);
                          }}
                        />
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
      </section>
      {editing ? (
        <GitHubAuthorizationDialog
          target={editing}
          onClose={() => {
            setEditing(null);
            void configs.refetch();
          }}
        />
      ) : null}
      {confirmDelete !== null ? (
        <ConfirmDialog
          title={`删除 GitHub 配置「${confirmDelete.name}」？`}
          description="删除后该 GitHub 配置及关联的 OAuth Secret 将被移除，操作不可恢复。"
          tone="danger"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          busy={deletingId === confirmDelete.id}
          error={deleteError}
          onConfirm={() => handleDelete(confirmDelete)}
          onCancel={() => {
            if (deletingId === null) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
        />
      ) : null}
    </>
  );
}

export function GitHubAuthorizationDialog({
  target,
  defaultName = '',
  onAuthorized,
  onClose,
}: {
  target: Schemas['GitHubConfig'] | 'new';
  defaultName?: string;
  onAuthorized?: () => void;
  onClose: () => void;
}) {
  const client = useQueryClient();
  const [id] = useState(() => crypto.randomUUID());
  const [name, setName] = useState(defaultName);
  const [started, setStarted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const key = ['github-authorization', id];
  const attempt = useQuery({
    queryKey: key,
    queryFn: () => getGitHubAuthorization(id),
    enabled: started,
    retry: false,
    refetchInterval: (query) =>
      !query.state.error && query.state.data && active(query.state.data.state) ? 1000 : false,
  });
  const missing = attempt.error instanceof ApiError && attempt.error.status === 404;
  const result = missing ? undefined : attempt.data;
  useEffect(() => {
    if (result) setError(null);
    if (result && !active(result.state)) {
      void client.invalidateQueries({ queryKey: ['github-configs'] });
      void invalidateGitHubDetails(client, result.configId);
      if (result.state === 'succeeded') onAuthorized?.();
    }
  }, [client, onAuthorized, result?.state, result?.configId]);

  async function close() {
    if (!started || missing || (result && !active(result.state))) {
      onClose();
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const cancelled = await cancelGitHubAuthorization(id);
      client.setQueryData(key, cancelled);
      if (cancelled.state === 'cancelled' || cancelled.state === 'expired' || cancelled.state === 'failed') onClose();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function start() {
    setBusy(true);
    setError(null);
    try {
      const accepted = await startGitHubAuthorization(id, target === 'new' ? { name } : { configId: target.id });
      client.setQueryData(key, accepted);
      setStarted(true);
    } catch (err) {
      setError(err);
      // A transport/5xx failure may follow dispatch. Only GET/DELETE may follow;
      // never retry PUT automatically or silently create another attempt.
      if (!(err instanceof ApiError) || err.status >= 500) setStarted(true);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog
      title={target === 'new' ? '新建 GitHub 配置' : `授权 ${target.name}`}
      dismissDisabled={busy || result?.state === 'saving'}
      onDismiss={() => void close()}
    >
      <div className="stack">
        <ol className="paseo-guide-list">
          <li>{target === 'new' ? '确认配置名称后，点击下方「网页授权」获取 8 位验证码' : '点击下方「网页授权」生成 8 位临时验证码'}</li>
          <li>打开 GitHub 验证链接，输入验证码并点击确认，系统会自动完成保存</li>
        </ol>
        {target === 'new' ? (
          <FormField label="名称" htmlFor="github-config-name">
            <input
              id="github-config-name"
              className="input"
              value={name}
              disabled={busy || started}
              maxLength={256}
              onChange={(event) => setName(event.target.value)}
              autoComplete="off"
            />
          </FormField>
        ) : null}
        <Disclosure title="查看请求权限与绑定说明" variant="inline" defaultOpen={target !== 'new' || Boolean(result?.grantedScopes)}>
          <div className="kv-grid">
            <Field label="应用">GitHub CLI</Field>
            <Field label="仓库范围">OAuth repo</Field>
            <Field label="请求权限">
              <span className="mono">repo, read:org, gist</span>
            </Field>
            <Field label="组织 / SSO">GitHub 审批及现有仓库权限</Field>
            {target !== 'new' ? (
              <>
                <Field label="账号">
                  {target.login || '—'} · ID {target.accountId || '—'}
                </Field>
                <Field label="共享环境">{target.workers.length}</Field>
              </>
            ) : null}
            {result?.grantedScopes ? (
              <div style={{ gridColumn: '1 / -1' }}>
                <Field label="实际权限">
                  <span className="mono">{result.grantedScopes.join(', ')}</span>
                </Field>
              </div>
            ) : null}
          </div>
        </Disclosure>
        {started ? (
          <div>
            <span className={authBadgeClass(result?.state)} role="status">
              <span className="badge-dot" aria-hidden="true" />
              {result ? STATUS[result.state] : '结果未确认'}
            </span>
          </div>
        ) : null}
        {result?.user_code && result.verification_uri ? (
          <div
            className="card-subtle stack-sm"
            style={{
              background: 'var(--info-bg)',
              borderColor: 'color-mix(in srgb, var(--info) 26%, transparent)',
            }}
          >
            <span className="field-label">验证码</span>
            <div className="row" style={{ gap: 12 }}>
              <strong className="mono" style={{ fontSize: 24, letterSpacing: '0.12em', lineHeight: 1.3 }}>
                {result.user_code}
              </strong>
              <CopyButton value={result.user_code} label="复制验证码" />
            </div>
            <a
              className="row small"
              style={{ color: 'var(--info)', gap: 6, overflowWrap: 'anywhere' }}
              href={result.verification_uri}
              target="_blank"
              rel="noreferrer"
            >
              {result.verification_uri}
              <Icon name="external" size={14} />
            </a>
          </div>
        ) : null}
        <ErrorBanner error={error ?? attempt.error ?? (result?.error ? new Error(result.error) : null)} />
        <div className="dialog-actions">
          <button
            type="button"
            className="btn"
            disabled={busy || result?.state === 'saving'}
            onClick={() => void close()}
          >
            {!started || (result && active(result.state)) ? '取消' : '关闭'}
          </button>
          {!started ? (
            <button
              type="button"
              className="btn btn-primary"
              disabled={busy || (target === 'new' && !name.trim())}
              onClick={() => void start()}
            >
              网页授权
            </button>
          ) : (
            <button
              type="button"
              className="btn"
              disabled={busy || attempt.isFetching}
              onClick={() => {
                setError(null);
                void attempt.refetch();
              }}
            >
              刷新状态
            </button>
          )}
        </div>
      </div>
    </Dialog>
  );
}
