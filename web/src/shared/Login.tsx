import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Navigate } from 'react-router-dom';
import { login } from './auth';
import projectLogo from '../assets/project-logo.png';
import { getSession } from './auth';
import { ErrorBanner, Loading, PasswordInput } from './ui';

export default function Login() {
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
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
            if (busy) return;
            const form = event.currentTarget;
            const fields = new FormData(form);
            const username = String(fields.get('username') ?? '');
            const password = String(fields.get('password') ?? '');
            setBusy(true);
            setError(null);
            try {
              const user = await login(username, password);
              form.reset();
              client.clear();
              client.setQueryData(['session'], user);
            } catch (error) {
              setError(error);
            } finally {
              setBusy(false);
            }
          }}
        >
          <div className="form-field">
            <label htmlFor="username">用户名</label>
            <input id="username" name="username" autoComplete="username" autoFocus required disabled={busy} />
          </div>
          <div className="form-field">
            <label htmlFor="password">密码</label>
            <PasswordInput id="password" name="password" autoComplete="current-password" disabled={busy} required />
          </div>
          <ErrorBanner error={error} />
          <button className="btn btn-primary" type="submit" disabled={busy}>
            {busy ? '登录中…' : '登录'}
          </button>
        </form>
      </section>
    </main>
  );
}
