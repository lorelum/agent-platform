import { useEffect } from 'react';
import { clearToken, getStoredToken } from './auth';
import { Icon } from './ui';
import Catalog, { CatalogProfileEditor } from './pages/Catalog';
import ContainerDetail from './pages/ContainerDetail';
import Containers from './pages/Containers';
import Gateway from './pages/Gateway';
import Login from './pages/Login';
import OmpConfigEditor from './pages/OmpConfigEditor';
import OmpConfigs from './pages/OmpConfigs';
import { navigate, useHash } from './router';

type Route =
  | { name: 'login' }
  | { name: 'containers' }
  | { name: 'containerDetail'; id: string }
  | { name: 'catalog' }
  | { name: 'catalogProfileEditor'; id: string }
  | { name: 'omp' }
  | { name: 'ompConfigEditor'; id: string }
  | { name: 'gateway' }
  | { name: 'notFound'; path: string };

function parseRoute(hash: string): Route {
  const path = hash.replace(/^#/, '') || '/';
  const seg = path.split('/').filter((s) => s !== '');
  if (seg.length === 0) return { name: 'containers' };
  if (seg[0] === 'login' && seg.length === 1) return { name: 'login' };
  if (seg[0] === 'containers' && seg.length === 1) return { name: 'containers' };
  if (seg[0] === 'containers' && seg.length === 2) return { name: 'containerDetail', id: safeDecode(seg[1]) };
  if (seg[0] === 'agent-config') {
    if (seg[1] === 'codex' && seg.length === 2) return { name: 'catalog' };
    if (seg[1] === 'codex' && seg.length === 3) return { name: 'catalogProfileEditor', id: safeDecode(seg[2]) };
    if (seg[1] === 'omp' && seg.length === 2) return { name: 'omp' };
    if (seg[1] === 'omp' && seg.length === 3) return { name: 'ompConfigEditor', id: safeDecode(seg[2]) };
  }
  if (seg[0] === 'gateway' && seg.length === 1) return { name: 'gateway' };
  return { name: 'notFound', path };
}

const NAV_ITEMS: Array<{ href: string; label: string; icon: 'server' | 'filter' | 'network' | 'edit' }> = [
  { href: '/containers', label: '容器', icon: 'server' },
  { href: '/agent-config/codex', label: 'Agent 配置', icon: 'filter' },
  { href: '/gateway', label: '网关', icon: 'network' },
];

export default function App() {
  const hash = useHash();
  const route = parseRoute(hash);
  const authed = getStoredToken() !== null;

  // 路由守卫：未登录不先渲染受保护页面，避免页面闪现并发出无 token 请求。
  useEffect(() => {
    if (route.name !== 'login' && !authed) navigate('/login');
    if (route.name === 'login' && authed) navigate('/containers');
  }, [route.name, authed]);

  let page: React.ReactNode;
  if (!authed && route.name !== 'login') {
    page = <Login />;
  } else if (authed && route.name === 'login') {
    page = <Containers />;
  } else {
    switch (route.name) {
      case 'login':
        page = <Login />;
        break;
      case 'containers':
        page = <Containers />;
        break;
      case 'containerDetail':
        page = <ContainerDetail id={route.id} />;
        break;
      case 'catalog':
        page = <Catalog />;
        break;
      case 'catalogProfileEditor':
        page = <CatalogProfileEditor id={route.id} />;
        break;
      case 'omp':
        page = <OmpConfigs />;
        break;
      case 'ompConfigEditor':
        page = <OmpConfigEditor id={route.id} />;
        break;
      case 'gateway':
        page = <Gateway />;
        break;
      default:
        page = (
          <div className="page">
            <h2>未找到页面</h2>
            <p>路径 {route.path} 不存在。</p>
            <a className="btn btn-primary" href="#/containers">返回容器列表</a>
          </div>
        );
    }
  }

  const compactHeader = route.name === 'catalogProfileEditor' || route.name === 'ompConfigEditor';

  return (
    <div className="app">
      <header className={`topbar${compactHeader ? ' topbar-compact' : ''}`}>
        <div className="topbar-brand"><Icon name="server" size={17} /> AgentPlatform 控制台</div>
        {authed && !compactHeader ? (
          <nav className="topbar-nav" aria-label="主导航">
            {NAV_ITEMS.map((item) => (
              <a
                key={item.href}
                className={`topbar-link${isActive(route, item.href) ? ' active' : ''}`}
                aria-current={isActive(route, item.href) ? 'page' : undefined}
                href={`#${item.href}`}
              >
                <Icon name={item.icon} size={15} />
                {item.label}
              </a>
            ))}
            <button
              type="button"
              className="btn btn-ghost"
              title="退出登录"
              onClick={() => {
                clearToken();
                navigate('/login');
              }}
            >
              <Icon name="log-out" size={15} />
              登出
            </button>
          </nav>
        ) : null}
      </header>
      <main className="main">
        {route.name === 'catalog' || route.name === 'omp' ? (
          <div className="page">
            <h2>Agent 配置</h2>
            <nav className="omp-tabs" aria-label="Agent">
              <a className={`omp-tab${route.name === 'catalog' ? ' active' : ''}`} href="#/agent-config/codex">Codex</a>
              <a className={`omp-tab${route.name === 'omp' ? ' active' : ''}`} href="#/agent-config/omp">OMP</a>
            </nav>
          </div>
        ) : null}
        {page}
      </main>
    </div>
  );
}

function isActive(route: Route, href: string): boolean {
  const base = `/${href.split('/')[1]}`;
  const routeBase =
    route.name === 'containerDetail' ? '/containers'
      : route.name === 'catalogProfileEditor' || route.name === 'ompConfigEditor' || route.name === 'catalog' || route.name === 'omp' ? '/agent-config'
      : route.name === 'notFound' ? ''
      : `/${route.name}`;
  return routeBase === base;
}

function safeDecode(value: string): string {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}
