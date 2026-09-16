import { useState } from 'react';
import { withNetworkGuard } from '../api/client';
import { login } from '../api/endpoints';
import { storeToken } from '../auth';
import { navigate } from '../router';
import { ErrorBanner } from '../ui';

export default function Login() {
  const [token, setToken] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  async function onSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (busy || token === '') return;
    setBusy(true);
    setError(null);
    try {
      // 204 = 校验通过（不回显 token）；401 = token 无效
      await withNetworkGuard(() => login(token));
      storeToken(token);
      navigate('/containers');
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="page page-narrow">
      <h2>登录</h2>
      <p className="muted">输入管理员 token（CONTROL_PLANE_TOKEN）校验后进入运维控制台。</p>
      <form onSubmit={onSubmit} className="stack">
        <input
          type="password"
          placeholder="管理员 token"
          value={token}
          onChange={(e) => setToken(e.target.value)}
          autoFocus
          autoComplete="off"
        />
        <button type="submit" className="btn btn-primary" disabled={busy || token === ''}>
          {busy ? '校验中…' : '登录'}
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
