import { lazy, Suspense, useEffect, useMemo, useState } from 'react';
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
import Login from './shared/Login';
import projectLogo from './assets/project-logo.png';
import { getSession, logout } from './shared/auth';
import type { Account } from './shared/auth';
import type { IconName } from './shared/ui';
import { ErrorBanner, Icon, Loading, SelectMenu } from './shared/ui';
import { AssemblyFeedback } from './features/assembly/AssemblyFeedback';

const Catalog = lazy(() => import('./features/assembly/Catalog'));
const CatalogProfileEditor = lazy(() =>
  import('./features/assembly/Catalog').then((module) => ({ default: module.CatalogProfileEditor })),
);
const Containers = lazy(() => import('./features/environments/Containers'));
const ContainerDetail = lazy(() => import('./features/environments/ContainerDetail'));
const CreateEnvironment = lazy(() => import('./features/environments/CreateEnvironment'));
const Gateway = lazy(() => import('./features/gateway/Gateway'));
const OmpConfigs = lazy(() => import('./features/assembly/OmpConfigs'));
const OmpConfigEditor = lazy(() => import('./features/assembly/OmpConfigEditor'));
const CustomAgents = lazy(() => import('./features/custom-agents/Catalog'));
const CustomAgentEditor = lazy(() => import('./features/custom-agents/ProfileEditor'));
const RunHistory = lazy(() => import('./features/custom-agents/RunHistory'));
const RuntimeAssets = lazy(() => import('./features/runtime-assets/RuntimeAssets'));
const ExecutionEnvironments = lazy(() => import('./features/executions/ExecutionEnvironments'));
const Skills = lazy(() => import('./features/assembly/Skills'));
const SkillDetail = lazy(() => import('./features/assembly/SkillDetail'));
const ExternalCLI = lazy(() => import('./features/assembly/ExternalCLI'));
const Instructions = lazy(() => import('./features/assembly/Instructions'));
const MCP = lazy(() => import('./features/assembly/MCP'));
const Plugins = lazy(() => import('./features/assembly/Plugins'));
const AccountSettings = lazy(() => import('./features/Accounts').then((module) => ({ default: module.AccountSettings })));
const Users = lazy(() => import('./features/Accounts').then((module) => ({ default: module.Users })));

const queryClient = new QueryClient({
  defaultOptions: {
    queries: { retry: false, staleTime: 15_000, refetchOnWindowFocus: true },
    mutations: { retry: false },
  },
});
// Allocate the remount key with the client, including identity-only scope changes.
let resourceScopeKey = 0;
async function clearSession(client: QueryClient) {
  await client.cancelQueries();
  // Keep the observed session query so the empty identity reaches SessionGate.
  client.setQueryData(['session'], null);
  client.removeQueries({ predicate: (query) => query.queryKey[0] !== 'session' });
  client.getMutationCache().clear();
}
const navigation: { path: string; label: string; icon: IconName; group?: string }[] = [
  { path: '/environments', label: '常驻环境', icon: 'server', group: '工作环境' },
  { path: '/agent-runs', label: 'Agent 运行记录', icon: 'terminal' },
  { path: '/agent-config/codex', label: '原生 Agent 配置', icon: 'settings', group: '配置与接入' },
  { path: '/custom-agents', label: '自定义 Agent', icon: 'agent' },
  { path: '/gateway', label: '模型网关', icon: 'network' },
  { path: '/skills', label: 'Skill', icon: 'skill', group: '环境装配' },
  { path: '/instructions', label: '用户指令', icon: 'instructions' },
  { path: '/mcp', label: 'MCP', icon: 'mcp' },
  { path: '/plugins', label: 'Plugin', icon: 'package' },
  { path: '/external-cli', label: '外部 CLI', icon: 'terminal' },
  { path: '/runtime-assets', label: '运行资产', icon: 'layers', group: '系统' },
  { path: '/execution-environments', label: '任务环境', icon: 'jobs' },
  { path: '/account', label: '个人账号', icon: 'user', group: '账号' },
  { path: '/users', label: '用户管理', icon: 'users' },
];
function SessionGate() {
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
  if (session.data && session.data.mustChangePassword && location.pathname !== '/account')
    return <Navigate to="/account" replace />;
  return session.data ? <Shell user={session.data} /> : <Navigate to="/login" replace />;
}
function Shell({ user }: { user: Account }) {
  const location = useLocation();
  const client = useQueryClient();
  const [mobileOpen, setMobileOpen] = useState(false);
  const management = user.admin && new URLSearchParams(location.search).get('scope') === 'management';
  const target = management ? location.pathname : '';
  const resources = useMemo(() => {
    const scoped = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 15_000 }, mutations: { retry: false } } });
    scoped.setQueryData(['session'], user);
    return { client: scoped, key: ++resourceScopeKey };
  }, [user, management, target]);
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
            <Icon name="sidebar-left" />
          </button>
        </div>
        <nav>
          {navigation.filter((item) => item.path === '/account' || (!user.mustChangePassword && (user.admin || !['/gateway', '/runtime-assets', '/execution-environments', '/users'].includes(item.path)))).map((item) => (
            <div key={item.path}>
              {item.group ? <div className="nav-group sidebar-label">{item.group}</div> : null}
              <NavLink
                to={item.path}
                title={collapsed ? item.label : undefined}
                className={() =>
                  `nav-link${location.pathname.startsWith(item.path) || (item.path.startsWith('/agent-config') && location.pathname.startsWith('/agent-config')) ? ' active' : ''}`
                }
              >
                <Icon name={item.icon} size={18} weight="duotone" />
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
        <AssemblyFeedback key={`${user.id}:${user.admin}:${user.mustChangePassword}`} scope={management ? 'management' : 'owned'} pageClient={resources.client}>
          <Suspense fallback={<Loading />}>
            {/* Identity edits share SessionGate's cache; resource pages keep scoped caches. */}
            <QueryClientProvider key={location.pathname === '/account' ? 'session' : resources.key} client={location.pathname === '/account' ? client : resources.client}><Outlet /></QueryClientProvider>
          </Suspense>
        </AssemblyFeedback>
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
      { path: '/account', element: <AccountSettings /> },
      { path: '/users', element: <Users /> },
      { index: true, element: <Navigate to="/environments" replace /> },
      { path: '/environments', element: <Containers /> },
      { path: '/environments/new', element: <CreateEnvironment /> },
      { path: '/environments/:id', element: <EnvironmentRoute /> },
      { path: '/agent-runs', element: <RunHistory /> },
      { path: '/agent-runs/:runId', element: <RunHistory /> },
      { path: '/agent-config/codex', element: <Catalog /> },
      { path: '/agent-config/codex/:id', element: <CodexRoute /> },
      { path: '/agent-config/omp', element: <OmpConfigs /> },
      { path: '/agent-config/omp/:id', element: <OmpRoute /> },
      { path: '/custom-agents', element: <CustomAgents /> },
      { path: '/custom-agents/new', element: <CustomAgentEditor /> },
      { path: '/custom-agents/p/:id', element: <CustomAgentEditor /> },
      { path: '/skills', element: <Skills /> },
      { path: '/skills/:id', element: <SkillDetail /> },
      { path: '/instructions', element: <Instructions /> },
      { path: '/mcp', element: <MCP /> },
      { path: '/plugins', element: <Plugins /> },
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
