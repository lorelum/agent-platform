import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '@/api/client';
import { apiGet } from '@/api/client';
import { ActionButton } from '@/components/Button';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell } from '@/components/Layout';
import { UserDialog, type UserAction } from './AccountDialogs';

export function Users() {
  const client = useQueryClient();
  const users = useQuery({
    queryKey: ['users'],
    queryFn: () => apiGet<Schemas['AccountList']>('/v1/users'),
  });
  const [action, setAction] = useState<UserAction | null>(null);

  return (
    <PageShell>
      <PageHeader
        title="用户管理"
        actions={
          <>
            <button
              type="button"
              className="btn btn-ghost btn-icon-only btn-refresh"
              aria-label="刷新用户"
              title="刷新用户"
              disabled={users.isFetching}
              onClick={() => void users.refetch()}
            >
              <Icon name="refresh" size={14} className={users.isFetching ? 'spin' : undefined} />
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
              {users.data.items.map((user) => (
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
                        icon="refresh"
                        tone="primary"
                        title="生成新的临时密码并退出该用户现有登录会话"
                        onClick={() => setAction({ mode: 'confirm-reset', user })}
                      />
                      {user.enabled ? (
                        <ActionButton
                          label="禁用"
                          icon="power"
                          tone="danger"
                          title="禁用登录、退出当前会话，并自动休眠运行中的环境"
                          onClick={() => setAction({ mode: 'confirm-disable', user })}
                        />
                      ) : (
                        <ActionButton
                          label="启用"
                          icon="power"
                          tone="primary"
                          title="重新允许登录，并唤醒此前因禁用而休眠的环境"
                          onClick={() => setAction({ mode: 'confirm-enable', user })}
                        />
                      )}
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : !users.error ? (
        <EmptyState icon="users">
          <h3>暂无普通用户</h3>
          <p>创建团队成员账号并生成初始临时密码，随后可在列表中管理启停与重置密码。</p>
          <button type="button" className="btn btn-primary" onClick={() => setAction({ mode: 'create' })}>
            <Icon name="plus" size={14} />
            创建用户
          </button>
        </EmptyState>
      ) : null}

      {action ? (
        <UserDialog
          action={action}
          onTransition={setAction}
          onClose={() => setAction(null)}
          onSaved={() => {
            void client.invalidateQueries({ queryKey: ['users'] });
          }}
        />
      ) : null}
    </PageShell>
  );
}
