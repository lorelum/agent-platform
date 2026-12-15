import { Suspense, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { QueryClient, QueryClientProvider, useQuery, useQueryClient } from '@tanstack/react-query';
import { NavLink, Navigate, Outlet, useLocation } from 'react-router-dom';
import { getSession, logout } from '@/api/auth';
import type { Account } from '@/api/auth';
import { setAdminSession } from '@/api/client';
import type { IconName } from '@/components/Icon';
import { ErrorBanner } from '@/components/Feedback';
import { BrandMark, Icon } from '@/components/Icon';
import { Loading } from '@/components/Layout';
import { AssemblyFeedback, clearStoredActivity } from './AssemblyFeedback';

let resourceScopeKey = 0;

export async function clearSession(client: QueryClient) {
  setAdminSession(false);
  clearStoredActivity();
  await client.cancelQueries();
  client.setQueryData(['session'], null);
  client.removeQueries({ predicate: (query) => query.queryKey[0] !== 'session' });
  client.getMutationCache().clear();
}

export const NAVIGATION: { path: string; label: string; icon: IconName; group?: string; adminOnly?: boolean }[] = [
  { path: '/environments', label: '常驻环境', icon: 'server', group: '工作环境' },
  { path: '/agent-config/codex', label: '原生 Agent 配置', icon: 'settings', group: '配置与接入' },
  { path: '/custom-agents', label: '自定义 Agent', icon: 'agent' },
  { path: '/gateway', label: '模型网关', icon: 'network', adminOnly: true },
  { path: '/skills', label: 'Skill', icon: 'skill', group: '环境装配' },
  { path: '/instructions', label: '用户指令', icon: 'instructions' },
  { path: '/mcp', label: 'MCP', icon: 'mcp' },
  { path: '/plugins', label: 'Plugin', icon: 'package' },
  { path: '/external-cli', label: '外部 CLI', icon: 'terminal' },
  { path: '/runtime-assets', label: '运行资产', icon: 'layers', group: '系统', adminOnly: true },
  { path: '/account', label: '个人账号', icon: 'user', group: '账号' },
  { path: '/users', label: '用户管理', icon: 'users', adminOnly: true },
];

function isNavActive(itemPath: string, pathname: string) {
  return pathname.startsWith(itemPath) || (itemPath.startsWith('/agent-config') && pathname.startsWith('/agent-config'));
}

export function SessionGate() {
  const client = useQueryClient();
  const location = useLocation();
  const session = useQuery({
    queryKey: ['session'],
    queryFn: getSession,
    staleTime: Infinity,
    refetchOnWindowFocus: 'always',
  });

  useEffect(() => {
    const expired = () => {
      void clearSession(client);
    };
    window.addEventListener('ap-session-expired', expired);
    return () => window.removeEventListener('ap-session-expired', expired);
  }, [client]);

  if (session.isPending) {
    return (
      <div className="page page-narrow" style={{ paddingTop: 64 }}>
        <Loading />
      </div>
    );
  }
  if (session.error) {
    return (
      <div className="page page-narrow" style={{ paddingTop: 64 }}>
        <ErrorBanner error={session.error} />
        <div>
          <button type="button" className="btn btn-primary" onClick={() => void session.refetch()}>
            重试
          </button>
        </div>
      </div>
    );
  }
  if (session.data && session.data.mustChangePassword && location.pathname !== '/account') {
    return <Navigate to="/account" replace />;
  }
  return session.data ? <Shell user={session.data} /> : <Navigate to="/login" replace />;
}

function Shell({ user }: { user: Account }) {
  const location = useLocation();
  const client = useQueryClient();
  const [mobileOpen, setMobileOpen] = useState(false);

  const management = user.admin && new URLSearchParams(location.search).get('scope') === 'management';
  const target = management ? location.pathname : '';

  useLayoutEffect(() => {
    setAdminSession(user.admin);
    return () => setAdminSession(false);
  }, [user.admin]);

  const resources = useMemo(() => {
    const scoped = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 15_000 }, mutations: { retry: false } },
    });
    scoped.setQueryData(['session'], user);
    return { client: scoped, key: ++resourceScopeKey };
  }, [user, management, target]);

  const previousClientRef = useRef<QueryClient | null>(null);
  useEffect(() => {
    const prev = previousClientRef.current;
    if (prev && prev !== resources.client) {
      prev.clear();
    }
    previousClientRef.current = resources.client;
  }, [resources.client]);

  const [collapsed, setCollapsed] = useState(() => localStorage.getItem('ap-sidebar') === 'collapsed');
  const [theme, setTheme] = useState(() => localStorage.getItem('ap-theme') ?? 'system');
  const [logoutError, setLogoutError] = useState<unknown>(null);
  const [loggingOut, setLoggingOut] = useState(false);

  useEffect(() => {
    const media = window.matchMedia('(prefers-color-scheme: dark)');
    const apply = () => {
      document.documentElement.dataset.theme = theme === 'system' ? (media.matches ? 'dark' : 'light') : theme;
    };
    apply();
    media.addEventListener('change', apply);
    localStorage.setItem('ap-theme', theme);
    return () => media.removeEventListener('change', apply);
  }, [theme]);

  useEffect(() => {
    setMobileOpen(false);
  }, [location.pathname]);

  useEffect(() => {
    const item = NAVIGATION.find((entry) => isNavActive(entry.path, location.pathname));
    document.title = `${item?.label ?? '控制台'} · AgentPlatform`;
  }, [location.pathname]);

  const THEME_ORDER = ['system', 'light', 'dark'] as const;
  const THEME_META: Record<(typeof THEME_ORDER)[number], { icon: IconName; label: string }> = {
    system: { icon: 'desktop', label: '跟随系统' },
    light: { icon: 'sun', label: '浅色' },
    dark: { icon: 'moon', label: '深色' },
  };
  const activeTheme = (THEME_ORDER.includes(theme as (typeof THEME_ORDER)[number])
    ? theme
    : 'system') as (typeof THEME_ORDER)[number];
  const nextTheme = THEME_ORDER[(THEME_ORDER.indexOf(activeTheme) + 1) % THEME_ORDER.length];
  const themeMeta = THEME_META[activeTheme];
  const nextThemeMeta = THEME_META[nextTheme];

  const visibleNav = NAVIGATION.filter(
    (item) => item.path === '/account' || (!user.mustChangePassword && (user.admin || !item.adminOnly)),
  );
  const avatarInitial = (user.username || 'U').slice(0, 1).toUpperCase();

  return (
    <div className={`app-shell${collapsed ? ' sidebar-collapsed' : ''}${mobileOpen ? ' navigation-open' : ''}`}>
      <a
        className="skip-link"
        href="#main-content"
        onClick={(event) => {
          event.preventDefault();
          document.getElementById('main-content')?.focus();
        }}
      >
        跳到内容
      </a>

      <header className="mobile-header">
        <button
          type="button"
          className="btn btn-ghost btn-icon-only"
          aria-label="打开导航"
          onClick={() => setMobileOpen(true)}
        >
          <Icon name="menu" size={20} />
        </button>
        <span className="brand-mark">
          <BrandMark size={16} />
        </span>
        <span>AgentPlatform</span>
      </header>

      {mobileOpen ? (
        <button
          type="button"
          className="navigation-backdrop"
          aria-label="关闭导航"
          onClick={() => setMobileOpen(false)}
        />
      ) : null}

      <aside className="sidebar" aria-label="主导航">
        <div className="sidebar-brand">
          <span className="brand-mark">
            <BrandMark size={18} />
          </span>
          <span className="brand-name">AgentPlatform</span>
          <button
            type="button"
            className="btn btn-ghost btn-icon-only btn-small sidebar-toggle"
            aria-label={collapsed ? '展开导航' : '折叠导航'}
            onClick={() => {
              const next = !collapsed;
              setCollapsed(next);
              localStorage.setItem('ap-sidebar', next ? 'collapsed' : 'expanded');
            }}
          >
            <Icon name={collapsed ? 'sidebar-right' : 'sidebar-left'} size={16} />
          </button>
        </div>

        <nav className="sidebar-nav">
          {visibleNav.map((item) => (
            <div key={item.path}>
              {item.group ? <div className="nav-group sidebar-label">{item.group}</div> : null}
              <NavLink
                to={item.path}
                title={collapsed ? item.label : undefined}
                className={() => `nav-link${isNavActive(item.path, location.pathname) ? ' active' : ''}`}
              >
                <Icon name={item.icon} size={17} weight="duotone" />
                <span className="sidebar-label">{item.label}</span>
              </NavLink>
            </div>
          ))}
        </nav>

        <div className="sidebar-footer">
          <div className="sidebar-footer-bar">
            <NavLink
              to="/account"
              title={collapsed ? `${user.username} · 个人账号` : undefined}
              className={() => `sidebar-user${location.pathname === '/account' ? ' active' : ''}`}
            >
              <span className="sidebar-avatar" aria-hidden="true">
                {avatarInitial}
              </span>
              <span className="sidebar-user-meta">
                <span className="sidebar-user-name">{user.username}</span>
                <span className="sidebar-user-role">{user.admin ? '管理员' : '普通用户'}</span>
              </span>
            </NavLink>

            <div className="sidebar-footer-actions">
              <button
                type="button"
                className="btn btn-ghost btn-icon-only btn-small"
                aria-label={`外观：${themeMeta.label}，点击切换为${nextThemeMeta.label}`}
                title={`外观：${themeMeta.label}（点击切换为${nextThemeMeta.label}）`}
                onClick={() => setTheme(nextTheme)}
              >
                <Icon name={themeMeta.icon} size={15} />
              </button>
              <button
                type="button"
                className="btn btn-ghost btn-icon-only btn-small"
                disabled={loggingOut}
                aria-label="退出登录"
                title="退出登录"
                onClick={async () => {
                  setLoggingOut(true);
                  setLogoutError(null);
                  try {
                    await logout();
                    await clearSession(client);
                  } catch (err) {
                    setLogoutError(err);
                  } finally {
                    setLoggingOut(false);
                  }
                }}
              >
                <Icon name="log-out" size={15} />
              </button>
            </div>
          </div>
        </div>
      </aside>

      <main id="main-content" className="main" tabIndex={-1}>
        <ErrorBanner error={logoutError} />
        <AssemblyFeedback
          key={`${user.id}:${user.admin}:${user.mustChangePassword}`}
          scope={management ? 'management' : 'owned'}
          storageKey={`ap-activity:${user.id}`}
          pageClient={resources.client}
        >
          <Suspense fallback={<Loading />}>
            <QueryClientProvider
              key={location.pathname === '/account' ? 'session' : resources.key}
              client={location.pathname === '/account' ? client : resources.client}
            >
              <Outlet />
            </QueryClientProvider>
          </Suspense>
        </AssemblyFeedback>
      </main>
    </div>
  );
}
