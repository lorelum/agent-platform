import { useState } from 'react';
import { Link } from 'react-router-dom';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Info } from '@phosphor-icons/react';
import type { Schemas } from '../api/client';
import { authedFetch, expectNoContent, readJson } from '../api/client';
import { getSession, type Account } from '../shared/auth';
import { CopyButton, Dialog, EmptyState, ErrorBanner, Icon, Loading, PasswordInput } from '../shared/ui';

const usernamePattern = '[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}';
function validPassword(password: string) {
  const bytes = new TextEncoder().encode(password).length;
  return bytes >= 12 && bytes <= 72;
}
async function send(path: string, method: string, body: unknown) {
  return authedFetch(path, { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
}

export function AccountSettings() {
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const [editing, setEditing] = useState<'username' | 'password' | null>(null);
  const user = session.data;
  if (!user) return <Loading />;
  return <div className="page account-page">
    <div className="page-head"><h1>个人账号</h1></div>
    <div className="account-settings">
      {user.mustChangePassword ? <div className="banner banner-warning" role="status"><Icon name="alert" />请修改临时密码，随后重新登录。</div> : null}
      <section className="settings-section">
        <h3>基本信息</h3>
        <div className="account-group">
          <div className="settings-row"><span>用户名</span><div className="account-value"><span>{user.username}</span><button className="btn btn-small" disabled={user.mustChangePassword} onClick={() => setEditing('username')}><Icon name="edit" size={14} />修改</button></div></div>
          <div className="settings-row"><span>角色</span><span className="badge">{user.admin ? '管理员' : '普通用户'}</span></div>
          <div className="settings-row"><span>账号 ID</span><div className="account-value muted"><code>{user.id}</code><CopyButton value={user.id} /></div></div>
        </div>
      </section>
      <section className="settings-section">
        <h3>安全</h3>
        <div className="account-group">
          <div className="settings-row"><span>登录密码</span><div className="account-value">{user.mustChangePassword ? <span className="muted">待修改</span> : null}<button className={`btn btn-small${user.mustChangePassword ? ' btn-primary' : ''}`} onClick={() => setEditing('password')}>修改密码</button></div></div>
        </div>
      </section>
    </div>
    {editing ? <AccountDialog mode={editing} user={user} onClose={() => setEditing(null)} onRenamed={(saved) => {
      client.setQueryData(['session'], saved); setEditing(null);
    }} /> : null}
  </div>;
}
function AccountDialog({ mode, user, onClose, onRenamed }: { mode: 'username' | 'password'; user: Account; onClose: () => void; onRenamed: (user: Account) => void }) {
  const [username, setUsername] = useState(user.username);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [invalid, setInvalid] = useState<{ field: string; message: string } | null>(null);
  return <Dialog title={mode === 'username' ? '修改用户名' : '修改密码'} onDismiss={onClose} dismissDisabled={busy}>
    <form className="stack" onSubmit={async (event) => {
      event.preventDefault(); if (busy) return;
      const fields = new FormData(event.currentTarget);
      const currentPassword = String(fields.get('currentPassword') ?? '');
      const password = String(fields.get('newPassword') ?? '');
      const confirmation = String(fields.get('confirmPassword') ?? '');
      if (mode === 'password') {
        const message = !validPassword(password) ? '新密码需为 12–72 个 UTF-8 字节。'
          : password !== confirmation ? '两次输入的密码不一致。'
          : user.mustChangePassword && password === currentPassword ? '新密码不能与临时密码相同。' : '';
        if (message) {
          const field = validPassword(password) && password !== confirmation ? 'confirmPassword' : 'newPassword';
          setInvalid({ field, message }); setError(null);
          const input = event.currentTarget.elements.namedItem(field);
          if (input instanceof HTMLInputElement) input.focus();
          return;
        }
      }
      setBusy(true); setError(null); setInvalid(null);
      try {
        if (mode === 'username') {
          onRenamed(await readJson<Account>(await send('/v1/account', 'PATCH', { username } satisfies Schemas['RenameAccountRequest'])));
        } else {
          await expectNoContent(await send('/v1/account/password', 'POST', { currentPassword, password } satisfies Schemas['ChangePasswordRequest']));
          window.dispatchEvent(new Event('ap-session-expired'));
        }
      } catch (error) { setError(error); } finally { setBusy(false); }
    }}>
      <fieldset className="form-fields stack" disabled={busy}>
        {mode === 'username' ? <>
          <label className="form-field"><span>用户名</span><input autoComplete="username" autoFocus required pattern={usernamePattern} maxLength={64} value={username} onChange={(event) => setUsername(event.target.value)} /></label>
          <p className="form-hint">1–64 位英文字母、数字或 . _ -，以字母或数字开头。</p>
        </> : <>
          <label className="form-field"><span>当前账号</span><input name="username" autoComplete="username" value={user.username} readOnly /></label>
          <p className="form-hint">修改后，所有浏览器会话需重新登录。</p>
          <label className="form-field"><span>{user.mustChangePassword ? '当前临时密码' : '当前密码'}</span><PasswordInput name="currentPassword" autoComplete="current-password" required /></label>
          <label className="form-field"><span>新密码</span><PasswordInput name="newPassword" autoComplete="new-password" required aria-invalid={invalid?.field === 'newPassword'} onChange={() => setInvalid(null)} />{invalid?.field === 'newPassword' && <small role="alert">{invalid.message}</small>}</label>
          <label className="form-field"><span>确认新密码</span><PasswordInput name="confirmPassword" autoComplete="new-password" required aria-invalid={invalid?.field === 'confirmPassword'} onChange={() => setInvalid(null)} />{invalid?.field === 'confirmPassword' && <small role="alert">{invalid.message}</small>}</label>
          <p className="form-hint">12–72 个 UTF-8 字节。{user.mustChangePassword ? '新密码不能与临时密码相同。' : ''}</p>
        </>}
        <ErrorBanner error={error} />
        <div className="dialog-actions"><button className="btn" type="button" onClick={onClose}>取消</button><button className="btn btn-primary" disabled={busy || (mode === 'username' && username === user.username)}>{busy ? '保存中…' : mode === 'username' ? '保存' : '修改密码并退出'}</button></div>
      </fieldset>
    </form>
  </Dialog>;
}

type UserAction = { mode: 'create' } | { mode: 'reset' | 'toggle'; user: Account };
export function Users() {
  const client = useQueryClient();
  const users = useQuery({ queryKey: ['users'], queryFn: async () => readJson<Schemas['AccountList']>(await authedFetch('/v1/users')) });
  const [action, setAction] = useState<UserAction | null>(null);
  return <div className="page">
    <div className="page-head">
      <h1>用户管理</h1>
      <div className="row">
        <button className="btn" disabled={users.isFetching} onClick={() => void users.refetch()}><Icon name="refresh" />刷新</button>
        {users.data?.items.length ? <button className="btn btn-primary" onClick={() => setAction({ mode: 'create' })}><Icon name="plus" />创建用户</button> : null}
      </div>
    </div>
    <ErrorBanner error={users.error} />
    {users.isPending ? <Loading /> : users.data?.items.length ? <div className="table-scroll"><table className="table">
      <thead><tr><th>用户名</th><th>账号 ID</th><th>状态</th><th aria-label="操作" /></tr></thead>
      <tbody>{users.data.items.map((user) => <tr key={user.id}>
        <td>{user.username}</td><td className="muted"><code>{user.id}</code></td><td>{!user.enabled ? '已禁用' : user.mustChangePassword ? '待改密' : '已启用'}</td>
        <td className="table-actions"><button className="btn btn-small btn-ghost" onClick={() => setAction({ mode: 'reset', user })}><Icon name="refresh" size={14} />重置密码</button><button className="btn btn-small btn-ghost" onClick={() => setAction({ mode: 'toggle', user })}><Icon name="power" size={14} />{user.enabled ? '禁用' : '启用'}</button></td>
      </tr>)}</tbody>
    </table></div> : !users.error ? <EmptyState icon="users">
      <strong>暂无普通用户</strong>
      <button className="btn btn-primary" onClick={() => setAction({ mode: 'create' })}><Icon name="plus" />创建用户</button>
    </EmptyState> : null}
    {action ? <UserDialog action={action} onClose={() => setAction(null)} onSaved={() => { void client.invalidateQueries({ queryKey: ['users'] }); }} /> : null}
  </div>;
}
function UserDialog({ action, onClose, onSaved }: { action: UserAction; onClose: () => void; onSaved: () => void }) {
  const [username, setUsername] = useState('');
  const [issued, setIssued] = useState<Schemas['PasswordIssue'] | null>(null);
  const [effects, setEffects] = useState<Schemas['UserEnabledResult'] | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const title = action.mode === 'create' ? '创建用户' : action.mode === 'reset' ? '重置密码' : action.user.enabled ? '禁用用户' : '启用用户';
  const needsAttention = (w: Schemas['WorkerAccountEffect']) => w.outcome === 'manual' || w.outcome === 'busy' || w.outcome === 'failed' || w.scale === 'failed' || !!w.error;
  const exceptions = effects?.workers.filter(needsAttention) ?? [];
  return <Dialog title={action.mode === 'create' ? title : `${title} · ${action.user.username}`} onDismiss={onClose} dismissDisabled={busy} wide={!!effects?.workers.length}>
    {effects ? <div className="stack">
      <div className="section-head"><h3>{effects.user.enabled ? '账号已启用' : '账号已禁用'}</h3><span className="resource-meta">{effects.workers.length} 台环境{exceptions.length ? ` · ${exceptions.length} 台需处理` : ''}</span></div>
      {effects.error ? <p role="alert">{effects.error}</p> : null}
      {effects.workers.length > 0 && <div className="table-scroll"><table className="table"><thead><tr><th>环境</th><th>本次结果</th><th>状态 / 缩容</th><th>处理依据</th></tr></thead><tbody>{[...exceptions, ...effects.workers.filter(w => !needsAttention(w))].map((worker) => <tr key={worker.id}>
        <td><Link to={`/environments/${encodeURIComponent(worker.id)}?scope=management`}>{worker.id}</Link></td>
        <td>{{ unchanged: '未改变', accepted: '已受理', busy: '忙碌', failed: '失败', manual: '需人工处理' }[worker.outcome]}</td>
        <td>{worker.accepted ? '操作已受理；' : ''}{worker.status ?? '未确认'}{worker.scale ? ` / ${worker.scale === 'requested' ? '已请求缩到 0，未证明停机' : worker.scale === 'failed' ? '缩容失败，对拍待收敛' : '未请求缩容'}` : ''}</td>
        <td>{worker.restorePending ? '禁用恢复选择保留' : '不属于待恢复选择'}{worker.error ? `；${worker.error}` : ''}</td>
      </tr>)}</tbody></table></div>}
      <div className="dialog-actions"><button className="btn btn-primary" onClick={onClose}>关闭</button></div>
    </div> : issued ? <div className="stack">
      <div className="banner banner-hint" role="status"><Info size={16} aria-hidden="true" /><span><strong>{issued.user.username}</strong> 的临时密码已生成，首次登录后必须设置个人密码。</span></div>
      <div className="form-field"><span>临时密码（仅此次显示）</span><div className="account-password-copy"><PasswordInput aria-label="临时密码" readOnly autoComplete="off" value={issued.temporaryPassword} /><CopyButton label="复制临时密码" value={issued.temporaryPassword} /></div></div>
      <div className="banner banner-warning" role="status"><Icon name="alert" /><span>请安全转交给用户。关闭后不能再次查看，遗失时重新重置。</span></div>
      <div className="dialog-actions"><button className="btn btn-primary" onClick={onClose}>完成</button></div>
    </div> : <form className="stack" onSubmit={async (event) => {
      event.preventDefault(); if (busy) return;
      setBusy(true); setError(null);
      try {
        if (action.mode === 'toggle') {
          setEffects(await readJson<Schemas['UserEnabledResult']>(await send(`/v1/users/${encodeURIComponent(action.user.id)}`, 'PATCH', { enabled: !action.user.enabled } satisfies Schemas['SetUserEnabledRequest'])));
        } else {
          setIssued(await readJson<Schemas['PasswordIssue']>(await send(action.mode === 'create' ? '/v1/users' : `/v1/users/${encodeURIComponent(action.user.id)}/password`, 'POST', action.mode === 'create' ? { username } satisfies Schemas['RenameAccountRequest'] : {})));
        }
        onSaved();
      } catch (error) { setError(error); } finally { setBusy(false); }
    }}>
      <fieldset className="form-fields stack" disabled={busy}>
        {action.mode === 'create' && <label className="form-field"><span>用户名</span><input autoComplete="off" autoFocus required pattern={usernamePattern} maxLength={64} value={username} onChange={(event) => setUsername(event.target.value)} /></label>}
        {action.mode === 'toggle' && action.user.enabled ? <div className="banner banner-warning" role="status"><Icon name="alert" /><span>先禁用账号并撤销全部平台会话，再逐实例尝试释放算力。持久数据保留；任务会中断，内存和非持久文件可能丢失。实际停机后原生连接断开，不承诺瞬时断开所有客户端。</span></div> : action.mode !== 'create' ? <p>{action.mode === 'toggle' ? '先允许重新登录，再仅唤醒因本次禁用释放且此前正常运行的环境；原已释放或失败的不启动。忙碌/失败需管理员后续显式处理。' : '系统将生成独立临时密码，仅在成功后显示。用户须在登录后设置个人密码。重置会撤销该用户全部浏览器会话。'}</p> : null}
        <ErrorBanner error={error} />
        <div className="dialog-actions"><button className="btn" type="button" onClick={onClose}>取消</button><button className={action.mode === 'reset' || (action.mode === 'toggle' && action.user.enabled) ? 'btn btn-danger' : 'btn btn-primary'}>{busy ? '处理中…' : title}</button></div>
      </fieldset>
    </form>}
  </Dialog>;
}
