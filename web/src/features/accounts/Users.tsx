import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';
import type { Account } from '@/api/auth';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, useToast } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell } from '@/components/Layout';
import { send, UserDialog, workerNeedsAttention, type UserAction } from './AccountDialogs';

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
