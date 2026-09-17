import { useState } from 'react';
import { withNetworkGuard } from '../api/client';
import { login } from '../api/endpoints';
import { storeToken } from '../auth';
import { navigate } from '../router';
import { ErrorBanner, Icon } from '../ui';

export default function Login() {
  const [token, setToken] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  async function onSubmit(e: React.FormEvent) {
    e.preventDefault();
    const candidate = token.trim();
    if (busy || candidate === '') return;
    setBusy(true);
    setError(null);
    try {
      // 204 = 校验通过（不回显 token）；401 = token 无效
      await withNetworkGuard(() => login(candidate));
      storeToken(candidate);
      navigate('/containers');
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="page page-narrow">
      <div className="login-title"><span className="login-mark"><Icon name="server" size={20} /></span><h2>登录控制台</h2></div>
      <p id="login-help" className="muted">输入管理员 token（CONTROL_PLANE_TOKEN）校验后进入运维控制台。</p>
      <form onSubmit={onSubmit} className="stack">
        <label htmlFor="admin-token" className="field-label">管理员 token</label>
        <input
          id="admin-token"
          name="token"
          type="password"
          placeholder="管理员 token"
          value={token}
          onChange={(e) => setToken(e.target.value)}
          autoFocus
          autoComplete="off"
          aria-describedby="login-help"
          required
        />
        <button type="submit" className="btn btn-primary" disabled={busy || token.trim() === ''}>
          <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '校验中…' : '登录'}
        </button>
      </form>
      {error !== null ? (
        <div className="mt">
          <ErrorBanner error={error} />
        </div>
      ) : null}
    </div>
  );
}
