import { lazy, Suspense, useEffect, useState } from 'react';
import { QueryClient, QueryClientProvider, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  createHashRouter,
  NavLink,
  Navigate,
  Outlet,
  RouterProvider,
  useLocation,
  useParams,
} from 'react-router-dom';
import Login from './pages/Login';
import projectLogo from './assets/project-logo.png';
import { getSession, logout } from './auth';
import type { IconName } from './ui';
import { ErrorBanner, Icon, Loading, SelectMenu } from './ui';

const Catalog = lazy(() => import('./pages/Catalog'));
const CatalogProfileEditor = lazy(() =>
  import('./pages/Catalog').then((module) => ({ default: module.CatalogProfileEditor })),
);
const Containers = lazy(() => import('./pages/Containers'));
const ContainerDetail = lazy(() => import('./pages/ContainerDetail'));
const CreateEnvironment = lazy(() => import('./pages/CreateEnvironment'));
const Gateway = lazy(() => import('./pages/Gateway'));
const OmpConfigs = lazy(() => import('./pages/OmpConfigs'));
const OmpConfigEditor = lazy(() => import('./pages/OmpConfigEditor'));
const RuntimeAssets = lazy(() => import('./pages/RuntimeAssets'));
const ExecutionEnvironments = lazy(() => import('./pages/ExecutionEnvironments'));
const Skills = lazy(() => import('./pages/Skills'));
const SkillDetail = lazy(() => import('./pages/SkillDetail'));
const ExternalCLI = lazy(() => import('./pages/ExternalCLI'));
const Instructions = lazy(() => import('./pages/Instructions'));

const queryClient = new QueryClient({
  defaultOptions: {
    queries: { retry: false, staleTime: 15_000, refetchOnWindowFocus: true },
    mutations: { retry: false },
  },
});
async function clearSession(client: QueryClient) {
  await client.cancelQueries();
  // Keep the observed session query so its false value reaches SessionGate.
  client.setQueryData(['session'], false);
  client.removeQueries({ predicate: (query) => query.queryKey[0] !== 'session' });
  client.getMutationCache().clear();
}
const navigation: { path: string; label: string; icon: IconName; group?: string }[] = [
  { path: '/environments', label: '常驻环境', icon: 'server', group: '工作环境' },
  { path: '/agent-config/codex', label: 'Agent 配置', icon: 'settings', group: '配置与接入' },
  { path: '/gateway', label: '模型网关', icon: 'network' },
  { path: '/skills', label: 'Skill', icon: 'skill', group: '环境装配' },
  { path: '/instructions', label: '用户指令', icon: 'instructions' },
  { path: '/external-cli', label: '外部 CLI', icon: 'code' },
  { path: '/runtime-assets', label: '运行资产', icon: 'layers', group: '系统' },
  { path: '/execution-environments', label: '任务环境', icon: 'terminal' },
];
function SessionGate() {
  const client = useQueryClient();
  const session = useQuery({
    queryKey: ['session'],
    queryFn: getSession,
    staleTime: Infinity,
    refetchOnWindowFocus: true,
  });
  useEffect(() => {
    const expired = () => {
      void clearSession(client);
    };
    window.addEventListener('ap-session-expired', expired);
    return () => window.removeEventListener('ap-session-expired', expired);
  }, [client]);
  if (session.isPending) return <Loading />;
  if (session.error)
    return (
      <div className="page page-narrow">
        <ErrorBanner error={session.error} />
        <button className="btn" onClick={() => void session.refetch()}>
          重试
        </button>
      </div>
    );
  return session.data ? <Shell /> : <Navigate to="/login" replace />;
}
function Shell() {
  const location = useLocation();
  const client = useQueryClient();
  const [mobileOpen, setMobileOpen] = useState(false);
  const [collapsed, setCollapsed] = useState(() => localStorage.getItem('ap-sidebar') === 'collapsed');
  const [theme, setTheme] = useState(() => localStorage.getItem('ap-theme') ?? 'system');
  const [logoutError, setLogoutError] = useState<unknown>(null);
  const [loggingOut, setLoggingOut] = useState(false);
  useEffect(() => {
    const media = window.matchMedia('(prefers-color-scheme: dark)');
    const apply = () => {
      document.documentElement.dataset.theme =
        theme === 'system' ? (media.matches ? 'dark' : 'light') : theme;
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
    const item = navigation.find(
      (item) =>
        location.pathname.startsWith(item.path) ||
        (item.path.startsWith('/agent-config') && location.pathname.startsWith('/agent-config')),
    );
    document.title = `${item?.label ?? '控制台'} · AgentPlatform`;
  }, [location.pathname]);
  return (
    <div
      className={`app-shell${collapsed ? ' sidebar-collapsed' : ''}${mobileOpen ? ' navigation-open' : ''}`}
    >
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
          className="btn btn-ghost btn-icon-only"
          aria-label="打开导航"
          onClick={() => setMobileOpen(true)}
        >
          <Icon name="menu" size={20} />
        </button>
        <span>AgentPlatform</span>
      </header>
      {mobileOpen ? (
        <button className="navigation-backdrop" aria-label="关闭导航" onClick={() => setMobileOpen(false)} />
      ) : null}
      <aside className="sidebar" aria-label="主导航">
        <div className="sidebar-brand">
          <span className="brand-mark">
            <img src={projectLogo} alt="" width={30} height={30} />
          </span>
          <span className="sidebar-label">AgentPlatform</span>
          <button
            className="btn btn-ghost btn-icon-only sidebar-toggle"
            aria-label={collapsed ? '展开导航' : '折叠导航'}
            onClick={() => {
              setCollapsed(!collapsed);
              localStorage.setItem('ap-sidebar', collapsed ? 'expanded' : 'collapsed');
            }}
          >
            <Icon name="menu" />
          </button>
        </div>
        <nav>
          {navigation.map((item) => (
            <div key={item.path}>
              {item.group ? <div className="nav-group sidebar-label">{item.group}</div> : null}
              <NavLink
                to={item.path}
                title={collapsed ? item.label : undefined}
                className={() =>
                  `nav-link${location.pathname.startsWith(item.path) || (item.path.startsWith('/agent-config') && location.pathname.startsWith('/agent-config')) ? ' active' : ''}`
                }
              >
                <Icon name={item.icon} size={18} />
                <span className="sidebar-label">{item.label}</span>
              </NavLink>
            </div>
          ))}
        </nav>
        <div className="sidebar-footer">
          <div className="theme-control">
            <SelectMenu
              ariaLabel="外观"
              popupClassName="choice-picker"
              icon={theme === 'dark' ? 'moon' : theme === 'light' ? 'sun' : 'desktop'}
              value={theme}
              onChange={setTheme}
              options={[
                { value: 'system', triggerLabel: '跟随系统', label: <span className="select-value"><Icon name="desktop" size={16} />跟随系统</span> },
                { value: 'light', triggerLabel: '浅色', label: <span className="select-value"><Icon name="sun" size={16} />浅色</span> },
                { value: 'dark', triggerLabel: '深色', label: <span className="select-value"><Icon name="moon" size={16} />深色</span> },
              ]}
            />
          </div>
          <button
            type="button"
            className="nav-link"
            disabled={loggingOut}
            title="退出登录"
            onClick={async () => {
              setLoggingOut(true);
              setLogoutError(null);
              try {
                await logout();
                await clearSession(client);
              } catch (error) {
                setLogoutError(error);
              } finally {
                setLoggingOut(false);
              }
            }}
          >
            <Icon name="log-out" size={18} />
            <span className="sidebar-label">退出登录</span>
          </button>
        </div>
      </aside>
      <main id="main-content" className="main" tabIndex={-1}>
        <ErrorBanner error={logoutError} />
        <Suspense fallback={<Loading />}>
          <Outlet />
        </Suspense>
      </main>
    </div>
  );
}
function EnvironmentRoute() {
  const { id } = useParams();
  return <ContainerDetail key={id} id={id!} />;
}
function CodexRoute() {
  const { id } = useParams();
  return <CatalogProfileEditor key={id} id={id!} />;
}
function OmpRoute() {
  const { id } = useParams();
  return <OmpConfigEditor key={id} id={id!} />;
}
const router = createHashRouter([
  { path: '/login', element: <Login /> },
  {
    element: <SessionGate />,
    children: [
      { index: true, element: <Navigate to="/environments" replace /> },
      { path: '/environments', element: <Containers /> },
      { path: '/environments/new', element: <CreateEnvironment /> },
      { path: '/environments/:id', element: <EnvironmentRoute /> },
      { path: '/agent-config/codex', element: <Catalog /> },
      { path: '/agent-config/codex/:id', element: <CodexRoute /> },
      { path: '/agent-config/omp', element: <OmpConfigs /> },
      { path: '/agent-config/omp/:id', element: <OmpRoute /> },
      { path: '/skills', element: <Skills /> },
      { path: '/skills/:id', element: <SkillDetail /> },
      { path: '/instructions', element: <Instructions /> },
      { path: '/gateway', element: <Gateway /> },
      { path: '/external-cli', element: <ExternalCLI /> },
      { path: '/runtime-assets', element: <RuntimeAssets /> },
      { path: '/execution-environments', element: <ExecutionEnvironments /> },
      {
        path: '*',
        element: (
          <div className="page">
            <h1>页面不存在</h1>
            <NavLink className="btn" to="/environments">
              返回常驻环境
            </NavLink>
          </div>
        ),
      },
    ],
  },
]);
export default function App() {
  return (
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
}
