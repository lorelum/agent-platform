import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Navigate } from 'react-router-dom';
import { login } from './auth';
import projectLogo from '../assets/project-logo.png';
import { getSession } from './auth';
import { ErrorBanner, Loading } from './ui';

export default function Login() {
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  if (session.isPending)
    return (
      <main className="login-page">
        <Loading />
      </main>
    );
  if (session.data) return <Navigate to={session.data.admin && !session.data.mustChangePassword ? '/environments' : '/account'} replace />;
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
            if (busy || !username || !password) return;
            setBusy(true);
            setError(null);
            try {
              const user = await login(username, password);
              setPassword('');
              client.clear();
              client.setQueryData(['session'], user);
            } catch (error) {
              setError(error);
            } finally {
              setBusy(false);
            }
          }}
        >
          <label htmlFor="username">用户名</label>
          <input id="username" value={username} onChange={(event) => setUsername(event.target.value)}
            autoComplete="username" autoFocus required disabled={busy} />
          <label htmlFor="password">密码</label>
          <input
            id="password"
            type="password"
            value={password}
            onChange={(event) => setPassword(event.target.value)}
            autoComplete="current-password"
            disabled={busy}
            required
          />
          <ErrorBanner error={error} />
          <button className="btn btn-primary" type="submit" disabled={busy || !username || !password}>
            {busy ? '登录中…' : '登录'}
          </button>
        </form>
      </section>
    </main>
  );
}
