import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../api/client';
import { authedFetch, expectNoContent, readJson } from '../api/client';
import { getSession, type Account } from '../shared/auth';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, InfoBanner, Loading } from '../shared/ui';

const usernamePattern = '[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}';
const passwordHint = '密码须为 12–72 个 UTF-8 字节；不会显示或读回已保存的密码。';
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
  const [draft, setDraft] = useState<string | null>(null);
  const [currentPassword, setCurrentPassword] = useState('');
  const [password, setPassword] = useState('');
  const [confirmation, setConfirmation] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState('');
  const user = session.data;
  if (!user) return <Loading />;
  const username = draft ?? user.username;
  return <div className="page page-narrow stack">
    <div className="page-head"><div><h1>个人账号</h1><p>管理登录信息；用户名修改不会改变账号身份。</p></div></div>
    <ErrorBanner error={error} />
    {notice ? <InfoBanner title={notice} /> : null}
    {!user.admin ? <InfoBanner title="业务资源暂未向普通用户开放"><p>账号功能不代表资源授权及 Paseo 隔离已完成。</p></InfoBanner> : null}
    <section className="card stack">
      <div className="section-head"><h2>账号信息</h2></div>
      <Field label="稳定账号 ID">{user.id}</Field>
      <Field label="角色">{user.admin ? '管理员' : '普通用户'}</Field>
      <form className="stack" onSubmit={async (event) => {
        event.preventDefault(); if (busy) return;
        setBusy(true); setError(null); setNotice('');
        try {
          const saved = await readJson<Account>(await send('/v1/account', 'PATCH', { username } satisfies Schemas['RenameAccountRequest']));
          client.setQueryData(['session'], saved); setDraft(null); setNotice('用户名已更新，现有会话保持有效。');
        } catch (error) { setError(error); } finally { setBusy(false); }
      }}>
        <label className="form-field"><span>用户名</span><input autoComplete="username" required pattern={usernamePattern} maxLength={64} value={username} disabled={busy} onChange={(event) => setDraft(event.target.value)} /></label>
        <p className="form-hint">1–64 个英文字母、数字、点、下划线或连字符，以字母或数字开头；区分大小写。</p>
        <div><button className="btn btn-primary" disabled={busy || username === user.username}>保存用户名</button></div>
      </form>
    </section>
    <section className="card stack">
      <div className="section-head"><div><h2>修改密码</h2><p>成功后将退出此账号的全部浏览器会话，需要重新登录。</p></div></div>
      <form className="stack" onSubmit={async (event) => {
        event.preventDefault(); if (busy || password !== confirmation || !validPassword(password)) return;
        setBusy(true); setError(null); setNotice('');
        try {
          await expectNoContent(await send('/v1/account/password', 'POST', { currentPassword, password } satisfies Schemas['ChangePasswordRequest']));
          setCurrentPassword(''); setPassword(''); setConfirmation('');
          window.dispatchEvent(new Event('ap-session-expired'));
        } catch (error) { setError(error); } finally { setBusy(false); }
      }}>
        <fieldset className="form-fields stack" disabled={busy}>
          <label className="form-field"><span>当前密码</span><input type="password" autoComplete="current-password" required value={currentPassword} onChange={(event) => setCurrentPassword(event.target.value)} /></label>
          <label className="form-field"><span>新密码</span><input type="password" autoComplete="new-password" required value={password} onChange={(event) => setPassword(event.target.value)} /></label>
          <label className="form-field"><span>确认新密码</span><input type="password" autoComplete="new-password" required value={confirmation} onChange={(event) => setConfirmation(event.target.value)} /></label>
          <p className="form-hint">{passwordHint}</p>
          {confirmation && confirmation !== password ? <p role="status">两次输入的密码不一致。</p> : null}
          <div><button className="btn btn-primary" disabled={!currentPassword || !validPassword(password) || confirmation !== password}>修改密码并退出</button></div>
        </fieldset>
      </form>
    </section>
  </div>;
}

type UserAction = { mode: 'create' } | { mode: 'reset' | 'toggle'; user: Account };
export function Users() {
  const client = useQueryClient();
  const users = useQuery({ queryKey: ['users'], queryFn: async () => readJson<Schemas['AccountList']>(await authedFetch('/v1/users')) });
  const [action, setAction] = useState<UserAction | null>(null);
  const [notice, setNotice] = useState('');
  return <div className="page stack">
    <div className="page-head"><div><h1>用户管理</h1><p>仅管理普通账号；禁用保留资源，不停止 worker，也不代表撤销 Paseo 原生访问。</p></div>
      <button className="btn btn-primary" onClick={() => setAction({ mode: 'create' })}><Icon name="plus" />创建用户</button>
    </div>
    <ErrorBanner error={users.error} />
    {notice ? <InfoBanner title={notice} /> : null}
    <div className="toolbar"><button className="btn btn-ghost" disabled={users.isFetching} onClick={() => void users.refetch()}><Icon name="refresh" />刷新</button></div>
    {users.isPending ? <Loading /> : users.data?.items.length ? <div className="table-scroll"><table className="table">
      <thead><tr><th>用户名</th><th>账号 ID</th><th>状态</th><th aria-label="操作" /></tr></thead>
      <tbody>{users.data.items.map((user) => <tr key={user.id}>
        <td>{user.username}</td><td><code>{user.id}</code></td><td>{user.enabled ? '已启用' : '已禁用'}</td>
        <td className="table-actions"><button className="btn btn-small btn-ghost" onClick={() => setAction({ mode: 'reset', user })}>重置密码</button>
          <button className="btn btn-small" onClick={() => setAction({ mode: 'toggle', user })}>{user.enabled ? '禁用' : '启用'}</button></td>
      </tr>)}</tbody>
    </table></div> : !users.error ? <EmptyState icon="settings">暂无普通用户。创建账号后，业务开放仍须完成联合隔离验收。</EmptyState> : null}
    {action ? <UserDialog action={action} onClose={() => setAction(null)} onSaved={() => {
      setAction(null); setNotice('账号操作已完成。'); void client.invalidateQueries({ queryKey: ['users'] });
    }} /> : null}
  </div>;
}
function UserDialog({ action, onClose, onSaved }: { action: UserAction; onClose: () => void; onSaved: () => void }) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [confirmation, setConfirmation] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const title = action.mode === 'create' ? '创建用户' : action.mode === 'reset' ? '重置密码' : action.user.enabled ? '禁用用户' : '启用用户';
  return <Dialog title={title} onDismiss={onClose} dismissDisabled={busy}>
    <form className="stack" onSubmit={async (event) => {
      event.preventDefault(); if (busy) return;
      setBusy(true); setError(null);
      try {
        if (action.mode === 'create') {
          await readJson<Account>(await send('/v1/users', 'POST', { username, password } satisfies Schemas['LoginRequest']));
        } else if (action.mode === 'reset') {
          await expectNoContent(await send(`/v1/users/${encodeURIComponent(action.user.id)}/password`, 'POST', { password } satisfies Schemas['PasswordRequest']));
        } else {
          await readJson<Account>(await send(`/v1/users/${encodeURIComponent(action.user.id)}`, 'PATCH', { enabled: !action.user.enabled } satisfies Schemas['SetUserEnabledRequest']));
        }
        setPassword(''); setConfirmation(''); onSaved();
      } catch (error) { setError(error); } finally { setBusy(false); }
    }}>
      <fieldset className="form-fields stack" disabled={busy}>
        {action.mode !== 'create' ? <p>目标账号：<strong>{action.user.username}</strong><br /><code>{action.user.id}</code></p> :
          <label className="form-field"><span>用户名</span><input autoComplete="off" autoFocus required pattern={usernamePattern} maxLength={64} value={username} onChange={(event) => setUsername(event.target.value)} /></label>}
        {action.mode === 'toggle' ? <p>{action.user.enabled ? '此账号的全部浏览器会话将失效，重新启用也不会恢复旧会话。资源及运行中的 worker 保留。' : '允许此账号重新登录；此前撤销的会话不会恢复。'}</p> : <>
          <label className="form-field"><span>{action.mode === 'create' ? '初始密码' : '新密码'}</span><input type="password" autoComplete="new-password" required value={password} onChange={(event) => setPassword(event.target.value)} /></label>
          <label className="form-field"><span>确认密码</span><input type="password" autoComplete="new-password" required value={confirmation} onChange={(event) => setConfirmation(event.target.value)} /></label>
          <p className="form-hint">{passwordHint}{action.mode === 'reset' ? '重置会撤销该用户全部浏览器会话。' : ''}</p>
          {confirmation && confirmation !== password ? <p role="status">两次输入的密码不一致。</p> : null}
        </>}
        <ErrorBanner error={error} />
        <div className="actions"><button className="btn" type="button" onClick={onClose}>取消</button><button className="btn btn-primary" disabled={action.mode !== 'toggle' && (!validPassword(password) || password !== confirmation)}>{busy ? '处理中…' : title}</button></div>
      </fieldset>
    </form>
  </Dialog>;
}
