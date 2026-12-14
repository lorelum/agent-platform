import { useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, expectNoContent, readJson } from '../../api/client';
import { getSession, type Account } from '../../shared/auth';
import {
  ActionButton,
  CopyButton,
  Dialog,
  EmptyState,
  ErrorBanner,
  FeedbackBanner,
  FormField,
  Icon,
  Loading,
  PageHeader,
  PageShell,
  PasswordInput,
  statusLabel,
  useToast,
} from '../../shared/ui';

const usernamePattern = '[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}';

function validPassword(password: string) {
  const bytes = new TextEncoder().encode(password).length;
  return bytes >= 12 && bytes <= 72;
}

async function send(path: string, method: string, body: unknown) {
  return authedFetch(path, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
}

export function AccountSettings() {
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const [editing, setEditing] = useState<'username' | 'password' | null>(null);
  const user = session.data;
  if (!user) return <Loading />;
  const initial = (user.username || 'U').slice(0, 1).toUpperCase();

  return (
    <PageShell>
      <PageHeader title="个人账号" />
      {user.mustChangePassword ? (
        <FeedbackBanner tone="warning">请修改临时密码，随后重新登录。</FeedbackBanner>
      ) : null}

      <section className="account-profile-card" aria-label="账号信息">
        <div className="account-profile-banner">
          <div className="row" style={{ gap: 14 }}>
            <span className="account-avatar-lg" aria-hidden="true">
              {initial}
            </span>
            <div className="stack-sm" style={{ gap: 3 }}>
              <div className="row" style={{ gap: 8 }}>
                <strong style={{ fontSize: 'var(--text-lg)' }}>{user.username}</strong>
                <span className={`chip${user.admin ? ' chip-signal' : ''}`}>
                  <Icon name={user.admin ? 'shield' : 'user'} size={13} />
                  {user.admin ? '管理员' : '普通用户'}
                </span>
              </div>
              <span className="muted small mono">{user.id}</span>
            </div>
          </div>
          <div className="row">
            <button
              type="button"
              className="btn btn-small"
              disabled={user.mustChangePassword}
              onClick={() => setEditing('username')}
            >
              <Icon name="edit" size={14} />
              修改用户名
            </button>
            <button
              type="button"
              className={`btn btn-small${user.mustChangePassword ? ' btn-primary' : ''}`}
              onClick={() => setEditing('password')}
            >
              修改密码
            </button>
          </div>
        </div>

        <div className="account-detail-row">
          <span className="field-label">用户名</span>
          <span style={{ fontWeight: 'var(--weight-medium)' }}>{user.username}</span>
          <button
            type="button"
            className="btn btn-ghost btn-small"
            disabled={user.mustChangePassword}
            onClick={() => setEditing('username')}
          >
            <Icon name="edit" size={14} />
            修改
          </button>
        </div>
        <div className="account-detail-row">
          <span className="field-label">账号 ID</span>
          <code className="mono" style={{ fontSize: 'var(--text-sm)' }}>{user.id}</code>
          <CopyButton value={user.id} label="复制账号 ID" />
        </div>
        <div className="account-detail-row">
          <span className="field-label">角色</span>
          <span className="row small" style={{ gap: 6 }}>
            <Icon name={user.admin ? 'shield' : 'user'} size={15} />
            {user.admin ? '管理员' : '普通用户'}
          </span>
          <span />
        </div>
        <div className="account-detail-row">
          <span className="field-label">登录密码</span>
          <span>
            {user.mustChangePassword ? (
              <span className="badge badge-warn">
                <span className="badge-dot" aria-hidden="true" />
                临时密码待修改
              </span>
            ) : (
              <span className="muted small">已设置个人密码</span>
            )}
          </span>
          <button
            type="button"
            className="btn btn-ghost btn-small"
            onClick={() => setEditing('password')}
          >
            修改密码
          </button>
        </div>
      </section>

      {editing ? (
        <AccountDialog
          mode={editing}
          user={user}
          onClose={() => setEditing(null)}
          onRenamed={(saved) => {
            client.setQueryData(['session'], saved);
            setEditing(null);
          }}
        />
      ) : null}
    </PageShell>
  );
}

function AccountDialog({
  mode,
  user,
  onClose,
  onRenamed,
}: {
  mode: 'username' | 'password';
  user: Account;
  onClose: () => void;
  onRenamed: (user: Account) => void;
}) {
  const [username, setUsername] = useState(user.username);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [invalid, setInvalid] = useState<{ field: string; message: string } | null>(null);

  return (
    <Dialog
      title={mode === 'username' ? '修改用户名' : '修改密码'}
      size={mode === 'username' ? 'compact' : 'default'}
      onDismiss={onClose}
      dismissDisabled={busy}
    >
      <form
        className="stack"
        onSubmit={async (event) => {
          event.preventDefault();
          if (busy) return;
          const fields = new FormData(event.currentTarget);
          const currentPassword = String(fields.get('currentPassword') ?? '');
          const password = String(fields.get('newPassword') ?? '');
          const confirmation = String(fields.get('confirmPassword') ?? '');
          if (mode === 'password') {
            const message = !validPassword(password)
              ? '新密码需为 12–72 个 UTF-8 字节。'
              : password !== confirmation
                ? '两次输入的密码不一致。'
                : user.mustChangePassword && password === currentPassword
                  ? '新密码不能与临时密码相同。'
                  : '';
            if (message) {
              const field = validPassword(password) && password !== confirmation ? 'confirmPassword' : 'newPassword';
              setInvalid({ field, message });
              setError(null);
              const input = event.currentTarget.elements.namedItem(field);
              if (input instanceof HTMLInputElement) input.focus();
              return;
            }
          }
          setBusy(true);
          setError(null);
          setInvalid(null);
          try {
            if (mode === 'username') {
              onRenamed(
                await readJson<Account>(
                  await send('/v1/account', 'PATCH', { username } satisfies Schemas['RenameAccountRequest']),
                ),
              );
            } else {
              await expectNoContent(
                await send('/v1/account/password', 'POST', {
                  currentPassword,
                  password,
                } satisfies Schemas['ChangePasswordRequest']),
              );
              window.dispatchEvent(new Event('ap-session-expired'));
            }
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
          {mode === 'username' ? (
            <FormField
              label="用户名"
              htmlFor="account-username"
              hint="1–64 位英文字母、数字或 . _ -，以字母或数字开头。"
            >
              <input
                id="account-username"
                autoComplete="username"
                autoFocus
                required
                pattern={usernamePattern}
                maxLength={64}
                value={username}
                onChange={(event) => setUsername(event.target.value)}
              />
            </FormField>
          ) : (
            <>
              <FormField
                label="当前账号"
                htmlFor="account-current-username"
                hint="修改后，所有浏览器会话需重新登录。"
              >
                <input
                  id="account-current-username"
                  name="username"
                  autoComplete="username"
                  value={user.username}
                  readOnly
                />
              </FormField>
              <FormField
                label={user.mustChangePassword ? '当前临时密码' : '当前密码'}
                htmlFor="account-current-password"
              >
                <PasswordInput
                  id="account-current-password"
                  name="currentPassword"
                  autoComplete="current-password"
                  required
                  disabled={busy}
                />
              </FormField>
              <FormField
                label="新密码"
                htmlFor="account-new-password"
                error={invalid?.field === 'newPassword' ? invalid.message : undefined}
              >
                <PasswordInput
                  id="account-new-password"
                  name="newPassword"
                  autoComplete="new-password"
                  required
                  aria-invalid={invalid?.field === 'newPassword'}
                  disabled={busy}
                  onChange={() => setInvalid(null)}
                />
              </FormField>
              <FormField
                label="确认新密码"
                htmlFor="account-confirm-password"
                error={invalid?.field === 'confirmPassword' ? invalid.message : undefined}
                hint={`12–72 个 UTF-8 字节。${user.mustChangePassword ? '新密码不能与临时密码相同。' : ''}`}
              >
                <PasswordInput
                  id="account-confirm-password"
                  name="confirmPassword"
                  autoComplete="new-password"
                  required
                  aria-invalid={invalid?.field === 'confirmPassword'}
                  disabled={busy}
                  onChange={() => setInvalid(null)}
                />
              </FormField>
            </>
          )}
          <ErrorBanner error={error} />
          <div className="dialog-actions">
            <button className="btn" type="button" onClick={onClose} disabled={busy}>
              取消
            </button>
            <button
              className="btn btn-primary"
              type="submit"
              disabled={busy || (mode === 'username' && username === user.username)}
            >
              {busy ? '保存中…' : mode === 'username' ? '保存' : '修改密码并退出'}
            </button>
          </div>
        </fieldset>
      </form>
    </Dialog>
  );
}

type UserAction =
  | { mode: 'create' }
  | { mode: 'issued'; user: Account; issued: Schemas['PasswordIssue'] }
  | { mode: 'effects'; user: Account; result: Schemas['UserEnabledResult'] };

function workerNeedsAttention(worker: Schemas['WorkerAccountEffect']) {
  return (
    worker.outcome === 'manual' ||
    worker.outcome === 'busy' ||
    worker.outcome === 'failed' ||
    worker.scale === 'failed' ||
    !!worker.error
  );
}

export function Users() {
  const client = useQueryClient();
  const toast = useToast();
  const users = useQuery({
    queryKey: ['users'],
    queryFn: async () => readJson<Schemas['AccountList']>(await authedFetch('/v1/users')),
  });
  const [action, setAction] = useState<UserAction | null>(null);
  const [busyUser, setBusyUser] = useState<{ id: string; op: 'reset' | 'enable' | 'disable' } | null>(null);
  const [actionError, setActionError] = useState<unknown>(null);

  async function handleResetPassword(user: Account) {
    setBusyUser({ id: user.id, op: 'reset' });
    setActionError(null);
    try {
      const issued = await readJson<Schemas['PasswordIssue']>(
        await send(`/v1/users/${encodeURIComponent(user.id)}/password`, 'POST', {}),
      );
      void client.invalidateQueries({ queryKey: ['users'] });
      setAction({ mode: 'issued', user, issued });
    } catch (err) {
      setActionError(err);
      toast.error(err instanceof Error ? err.message : `重置 ${user.username} 密码失败`);
    } finally {
      setBusyUser(null);
    }
  }

  async function handleEnableUser(user: Account) {
    setBusyUser({ id: user.id, op: 'enable' });
    setActionError(null);
    try {
      const result = await readJson<Schemas['UserEnabledResult']>(
        await send(`/v1/users/${encodeURIComponent(user.id)}`, 'PATCH', {
          enabled: true,
        } satisfies Schemas['SetUserEnabledRequest']),
      );
      void client.invalidateQueries({ queryKey: ['users'] });
      if (result.error || result.workers.some(workerNeedsAttention)) {
        setAction({ mode: 'effects', user, result });
      } else {
        toast.success(
          result.workers.length > 0
            ? `已启用「${user.username}」，正在唤醒 ${result.workers.length} 台环境`
            : `已启用账号「${user.username}」`,
        );
      }
    } catch (err) {
      setActionError(err);
      toast.error(err instanceof Error ? err.message : `启用 ${user.username} 失败`);
    } finally {
      setBusyUser(null);
    }
  }

  async function handleDisableUser(user: Account) {
    setBusyUser({ id: user.id, op: 'disable' });
    setActionError(null);
    try {
      const result = await readJson<Schemas['UserEnabledResult']>(
        await send(`/v1/users/${encodeURIComponent(user.id)}`, 'PATCH', {
          enabled: false,
        } satisfies Schemas['SetUserEnabledRequest']),
      );
      void client.invalidateQueries({ queryKey: ['users'] });
      if (result.error || result.workers.some(workerNeedsAttention)) {
        setAction({ mode: 'effects', user, result });
      } else {
        toast.success(
          result.workers.length > 0
            ? `已禁用「${user.username}」，正在休眠 ${result.workers.length} 台环境`
            : `已禁用账号「${user.username}」`,
        );
      }
    } catch (err) {
      setActionError(err);
      toast.error(err instanceof Error ? err.message : `禁用 ${user.username} 失败`);
    } finally {
      setBusyUser(null);
    }
  }

  return (
    <PageShell>
      <PageHeader
        title="用户管理"
        actions={
          <>
            <button
              type="button"
              className="btn"
              disabled={users.isFetching}
              onClick={() => void users.refetch()}
            >
              <Icon name="refresh" size={14} className={users.isFetching ? 'spin' : undefined} />
              刷新
            </button>
            {users.data?.items.length ? (
              <button type="button" className="btn btn-primary" onClick={() => setAction({ mode: 'create' })}>
                <Icon name="plus" size={14} />
                创建用户
              </button>
            ) : null}
          </>
        }
      />
      <ErrorBanner error={users.error} />
      <ErrorBanner error={actionError} />
      {users.isPending ? (
        <Loading />
      ) : users.data?.items.length ? (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>用户名</th>
                <th>账号 ID</th>
                <th>状态</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {users.data.items.map((user) => {
                const rowBusy = busyUser?.id === user.id;
                return (
                  <tr key={user.id}>
                    <td style={{ fontWeight: 500, whiteSpace: 'nowrap' }}>{user.username}</td>
                    <td className="muted" style={{ whiteSpace: 'nowrap' }}>
                      <code>{user.id}</code>
                    </td>
                    <td style={{ whiteSpace: 'nowrap' }}>
                      {!user.enabled ? (
                        <span className="badge badge-neutral">
                          <span className="badge-dot" aria-hidden="true" />
                          已禁用
                        </span>
                      ) : user.mustChangePassword ? (
                        <span className="badge badge-warn">
                          <span className="badge-dot" aria-hidden="true" />
                          待改密
                        </span>
                      ) : (
                        <span className="badge badge-ok">
                          <span className="badge-dot" aria-hidden="true" />
                          已启用
                        </span>
                      )}
                    </td>
                    <td className="col-actions">
                      <div className="table-actions">
                        <ActionButton
                          label="重置密码"
                          busyLabel="重置中…"
                          icon="refresh"
                          tone="primary"
                          busy={rowBusy && busyUser?.op === 'reset'}
                          disabled={busyUser !== null}
                          title="生成新的临时密码并退出该用户现有登录会话"
                          onClick={() => void handleResetPassword(user)}
                        />
                        {user.enabled ? (
                          <ActionButton
                            label="禁用"
                            busyLabel="禁用中…"
                            icon="power"
                            tone="danger"
                            busy={rowBusy && busyUser?.op === 'disable'}
                            disabled={busyUser !== null}
                            title="禁用登录、退出当前会话，并自动休眠运行中的环境"
                            onClick={() => void handleDisableUser(user)}
                          />
                        ) : (
                          <ActionButton
                            label="启用"
                            busyLabel="启用中…"
                            icon="power"
                            tone="primary"
                            busy={rowBusy && busyUser?.op === 'enable'}
                            disabled={busyUser !== null}
                            title="重新允许登录，并唤醒此前因禁用而休眠的环境"
                            onClick={() => void handleEnableUser(user)}
                          />
                        )}
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      ) : !users.error ? (
        <EmptyState icon="users">
          <h3>暂无普通用户</h3>
          <button type="button" className="btn btn-primary" onClick={() => setAction({ mode: 'create' })}>
            <Icon name="plus" size={14} />
            创建用户
          </button>
        </EmptyState>
      ) : null}

      {action ? (
        <UserDialog
          action={action}
          onClose={() => setAction(null)}
          onSaved={() => {
            void client.invalidateQueries({ queryKey: ['users'] });
          }}
        />
      ) : null}
    </PageShell>
  );
}

const OUTCOME_LABEL: Record<Schemas['WorkerAccountEffect']['outcome'], string> = {
  unchanged: '未变化',
  accepted: '已提交',
  busy: '处理中',
  failed: '失败',
  manual: '需手动处理',
};

function outcomeTone(outcome: Schemas['WorkerAccountEffect']['outcome']): string {
  switch (outcome) {
    case 'failed':
    case 'manual':
      return 'badge-error';
    case 'busy':
      return 'badge-warn';
    case 'accepted':
      return 'badge-info';
    default:
      return 'badge-neutral';
  }
}

function scaleSummary(scale?: Schemas['WorkerAccountEffect']['scale']): string {
  if (!scale) return '';
  if (scale === 'requested') return '正在休眠环境';
  if (scale === 'failed') return '休眠失败，请稍后核对';
  return '无需休眠';
}

function UserDialog({
  action,
  onClose,
  onSaved,
}: {
  action: UserAction;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [username, setUsername] = useState('');
  const [issued, setIssued] = useState<Schemas['PasswordIssue'] | null>(
    action.mode === 'issued' ? action.issued : null,
  );
  const effects = action.mode === 'effects' ? action.result : null;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const title =
    action.mode === 'create'
      ? '创建用户'
      : action.mode === 'issued'
        ? `重置密码 · ${action.user.username}`
        : `${action.result.user.enabled ? '启用结果' : '禁用结果'} · ${action.user.username}`;
  const exceptions = effects?.workers.filter(workerNeedsAttention) ?? [];

  return (
    <Dialog
      title={title}
      size={effects?.workers.length ? 'wide' : 'compact'}
      onDismiss={onClose}
      dismissDisabled={busy}
    >
      {effects ? (
        <div className="stack">
          <div className="section-head">
            <h3>{effects.user.enabled ? '账号已启用' : '账号已禁用'}</h3>
            <span className="muted small">
              {effects.workers.length} 台环境
              {exceptions.length ? ` · ${exceptions.length} 台需处理` : ''}
            </span>
          </div>
          {effects.error ? <FeedbackBanner tone="danger">{effects.error}</FeedbackBanner> : null}
          {effects.workers.length > 0 ? (
            <div className="table-wrap">
              <table className="table">
                <thead>
                  <tr>
                    <th>环境</th>
                    <th>结果</th>
                    <th>环境状态</th>
                    <th>说明</th>
                  </tr>
                </thead>
                <tbody>
                  {[...exceptions, ...effects.workers.filter((w) => !workerNeedsAttention(w))].map((worker) => {
                    const statusText = worker.status ? statusLabel(worker.status) : '状态待确认';
                    const scaleText = scaleSummary(worker.scale);
                    const stateLine = [statusText, scaleText].filter(Boolean).join(' · ');
                    const detailParts = [
                      worker.restorePending ? '待手动恢复' : '无需恢复',
                      worker.error || '',
                    ].filter(Boolean);
                    return (
                      <tr key={worker.id}>
                        <td style={{ whiteSpace: 'nowrap' }}>
                          <Link
                            to={`/environments/${encodeURIComponent(worker.id)}?scope=management`}
                            className="mono"
                            style={{ color: 'var(--signal)' }}
                          >
                            {worker.id}
                          </Link>
                        </td>
                        <td style={{ whiteSpace: 'nowrap' }}>
                          <span className={`badge ${outcomeTone(worker.outcome)}`}>
                            <span className="badge-dot" aria-hidden="true" />
                            {OUTCOME_LABEL[worker.outcome]}
                          </span>
                        </td>
                        <td>{stateLine}</td>
                        <td>{detailParts.join('；')}</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : null}
          <div className="dialog-actions">
            <button type="button" className="btn btn-primary" onClick={onClose}>
              关闭
            </button>
          </div>
        </div>
      ) : issued ? (
        <div className="stack">
          <FeedbackBanner tone="info">
            <span>
              <strong>{issued.user.username}</strong> 的临时密码已生成，首次登录后必须设置个人密码。
            </span>
          </FeedbackBanner>
          <FormField label="临时密码（仅此次显示）" htmlFor="issued-temp-password">
            <div className="copy-field">
              <input
                id="issued-temp-password"
                aria-label="临时密码"
                readOnly
                autoComplete="off"
                value={issued.temporaryPassword}
              />
              <div className="copy-field-actions">
                <CopyButton label="复制临时密码" value={issued.temporaryPassword} />
              </div>
            </div>
          </FormField>
          <FeedbackBanner tone="warning">
            <span>请安全转交给用户。关闭后不能再次查看，遗失时重新重置。</span>
          </FeedbackBanner>
          <div className="dialog-actions">
            <button type="button" className="btn btn-primary" onClick={onClose}>
              完成
            </button>
          </div>
        </div>
      ) : (
        <form
          className="stack"
          onSubmit={async (event) => {
            event.preventDefault();
            if (busy) return;
            setBusy(true);
            setError(null);
            try {
              setIssued(
                await readJson<Schemas['PasswordIssue']>(
                  await send('/v1/users', 'POST', { username } satisfies Schemas['RenameAccountRequest']),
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
          <fieldset
            className="stack"
            disabled={busy}
            style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
          >
            <FormField
              label="用户名"
              htmlFor="create-username"
              hint="1–64 位英文字母、数字或 . _ -，以字母或数字开头。"
            >
              <input
                id="create-username"
                autoComplete="off"
                autoFocus
                required
                pattern={usernamePattern}
                maxLength={64}
                value={username}
                onChange={(event) => setUsername(event.target.value)}
              />
            </FormField>
            <ErrorBanner error={error} />
            <div className="dialog-actions">
              <button className="btn" type="button" onClick={onClose} disabled={busy}>
                取消
              </button>
              <button type="submit" className="btn btn-primary" disabled={busy}>
                {busy ? '处理中…' : '创建用户'}
              </button>
            </div>
          </fieldset>
        </form>
      )}
    </Dialog>
  );
}
