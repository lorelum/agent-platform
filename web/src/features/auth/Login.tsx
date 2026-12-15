import { useEffect, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Navigate } from 'react-router-dom';
import { getSession, login } from '@/api/auth';
import { ErrorBanner } from '@/components/Feedback';
import { FormField, PasswordInput } from '@/components/Form';
import { BrandMark } from '@/components/Icon';
import { Loading } from '@/components/Layout';

export default function Login() {
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  useEffect(() => {
    document.title = '登录 · AgentPlatform';
  }, []);

  if (session.isPending) {
    return (
      <main className="login-page">
        <div className="login-panel">
          <Loading label="检查登录状态…" />
        </div>
      </main>
    );
  }

  if (session.data) {
    return <Navigate to={session.data.mustChangePassword ? '/account' : '/environments'} replace />;
  }

  return (
    <main className="login-page">
      <section className="login-panel">
        <div className="login-brand">
          <span className="brand-mark">
            <BrandMark size={20} />
          </span>
          <span>AgentPlatform</span>
        </div>

        <div className="login-head">
          <h1>登录控制台</h1>
          <p className="muted">管理你的常驻工作环境、配置与 Agent 能力。</p>
        </div>

        <form
          className="stack login-form"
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
            } catch (err) {
              setError(err);
            } finally {
              setBusy(false);
            }
          }}
        >
          <FormField label="用户名" htmlFor="username">
            <input
              id="username"
              name="username"
              placeholder="请输入用户名"
              autoComplete="username"
              autoFocus
              required
              disabled={busy}
            />
          </FormField>
          <FormField label="密码" htmlFor="password">
            <PasswordInput
              id="password"
              name="password"
              placeholder="请输入密码"
              autoComplete="current-password"
              disabled={busy}
              required
            />
          </FormField>
          <ErrorBanner error={error} />
          <button className="btn btn-primary" type="submit" disabled={busy}>
            {busy ? '登录中…' : '登录'}
          </button>
        </form>
      </section>
    </main>
  );
}
