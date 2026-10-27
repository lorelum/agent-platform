import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Navigate } from 'react-router-dom';
import { login } from '../api/endpoints';
import projectLogo from '../assets/project-logo.png';
import { getSession } from '../auth';
import { ErrorBanner, Loading } from '../ui';

export default function Login() {
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const [token, setToken] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  if (session.isPending)
    return (
      <main className="login-page">
        <Loading />
      </main>
    );
  if (session.data) return <Navigate to="/environments" replace />;
  return (
    <main className="login-page">
      <section className="login-panel">
        <div className="login-brand">
          <span className="brand-mark">
            <img src={projectLogo} alt="" width={30} height={30} />
          </span>
          AgentPlatform
        </div>
        <h1>登录控制台</h1>
        <form
          className="stack"
          onSubmit={async (event) => {
            event.preventDefault();
            if (busy || !token.trim()) return;
            setBusy(true);
            setError(null);
            try {
              await login(token.trim());
              setToken('');
              client.clear();
              client.setQueryData(['session'], true);
            } catch (error) {
              setError(error);
            } finally {
              setBusy(false);
            }
          }}
        >
          <label htmlFor="admin-token">管理员令牌</label>
          <input
            id="admin-token"
            type="password"
            value={token}
            onChange={(event) => setToken(event.target.value)}
            autoComplete="current-password"
            autoFocus
            required
          />
          <ErrorBanner error={error} />
          <button className="btn btn-primary" type="submit" disabled={busy || !token.trim()}>
            {busy ? '登录中…' : '登录'}
          </button>
        </form>
      </section>
    </main>
  );
}
