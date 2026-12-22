import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { apiSend } from '@/api/client';
import { getSession, logout, type Account } from '@/api/auth';
import { queryKeys } from '@/api/queryKeys';
import { clearSession } from '@/app/Shell';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { FormField, PasswordInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Loading, PageHeader, PageShell } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { usernamePattern, validPassword } from './AccountDialogs';

export function AccountSettings() {
  const client = useQueryClient();
  const navigate = useNavigate();
  const toast = useToast();
  const session = useQuery({ queryKey: queryKeys.session(), queryFn: getSession, staleTime: Infinity });
  const [editing, setEditing] = useState<'username' | 'password' | null>(null);
  const [loggingOut, setLoggingOut] = useState(false);
  const [logoutError, setLogoutError] = useState<unknown>(null);
  const user = session.data;
  if (!user) return <Loading />;
  const initial = (user.username || 'U').slice(0, 1).toUpperCase();

  async function onLogout() {
    if (loggingOut) return;
    setLoggingOut(true);
    setLogoutError(null);
    try {
      await logout();
      await clearSession(client);
    } catch (err) {
      setLogoutError(err);
    } finally {
      setLoggingOut(false);
    }
  }

  return (
    <PageShell>
      <PageHeader title="个人账号" subtitle="查看当前登录账号信息，修改用户名或登录密码。" />
      <ErrorBanner error={logoutError} />
      {user.mustChangePassword ? (
        <FeedbackBanner tone="warning">首次登录请先修改临时密码，保存后即可直接进入工作环境。</FeedbackBanner>
      ) : null}

      <section className="account-profile-card" aria-label="账号信息">
        <div className="account-profile-banner">
          <div className="row" style={{ gap: 14 }}>
            <span className="account-avatar-lg" aria-hidden="true">
              {initial}
            </span>
            <div className="stack-sm" style={{ gap: 3 }}>
              <div className="row">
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
              disabled={loggingOut}
              onClick={() => void onLogout()}
            >
              <Icon name="log-out" size={14} />
              {loggingOut ? '退出中…' : '退出登录'}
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
            className={`btn btn-small${user.mustChangePassword ? ' btn-primary' : ' btn-ghost'}`}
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
            client.setQueryData(queryKeys.session(), saved);
            setEditing(null);
          }}
          onPasswordChanged={(updated, wasMustChange) => {
            setEditing(null);
            if (!updated) {
              window.dispatchEvent(new Event('ap-session-expired'));
              return;
            }
            client.setQueryData(queryKeys.session(), updated);
            toast.success(wasMustChange ? '密码已设置，欢迎使用 AgentPlatform' : '密码已修改，其他设备会话已退出');
            if (wasMustChange) {
              navigate('/environments', { replace: true });
            }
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
  onPasswordChanged,
}: {
  mode: 'username' | 'password';
  user: Account;
  onClose: () => void;
  onRenamed: (user: Account) => void;
  onPasswordChanged: (updated: Account | null, wasMustChange: boolean) => void;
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
                await apiSend<Account>('/v1/account', 'PATCH', { username } satisfies Schemas['RenameAccountRequest']),
              );
            } else {
              await apiSend<void>('/v1/account/password', 'POST', {
                currentPassword,
                password,
              } satisfies Schemas['ChangePasswordRequest']);
              let refreshed: Account | null = null;
              try {
                refreshed = await getSession();
              } catch {
                refreshed = null;
              }
              onPasswordChanged(refreshed, user.mustChangePassword);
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
                hint="修改后将保持当前登录状态，其他设备上的会话将自动退出。"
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
              {busy ? '保存中…' : mode === 'username' ? '保存' : '保存新密码'}
            </button>
          </div>
        </fieldset>
      </form>
    </Dialog>
  );
}
