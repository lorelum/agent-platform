import { useEffect } from 'react';
import { clearToken, getStoredToken } from './auth';
import Catalog from './pages/Catalog';
import ContainerDetail from './pages/ContainerDetail';
import Containers from './pages/Containers';
import Gateway from './pages/Gateway';
import Login from './pages/Login';
import { navigate, useHash } from './router';

type Route =
  | { name: 'login' }
  | { name: 'containers' }
  | { name: 'containerDetail'; id: string }
  | { name: 'catalog' }
  | { name: 'gateway' }
  | { name: 'notFound'; path: string };

function parseRoute(hash: string): Route {
  const path = hash.replace(/^#/, '') || '/';
  const seg = path.split('/').filter((s) => s !== '');
  if (seg.length === 0) return { name: 'containers' };
  if (seg[0] === 'login') return { name: 'login' };
  if (seg[0] === 'containers' && seg.length === 1) return { name: 'containers' };
  if (seg[0] === 'containers' && seg.length === 2) return { name: 'containerDetail', id: decodeURIComponent(seg[1]) };
  if (seg[0] === 'catalog' && seg.length === 1) return { name: 'catalog' };
  if (seg[0] === 'gateway' && seg.length === 1) return { name: 'gateway' };
  return { name: 'notFound', path };
}

const NAV_ITEMS: Array<{ href: string; label: string }> = [
  { href: '/containers', label: '容器' },
  { href: '/catalog', label: 'Catalog' },
  { href: '/gateway', label: '网关' },
];

export default function App() {
  const hash = useHash();
  const route = parseRoute(hash);
  const authed = getStoredToken() !== null;

  // 路由守卫：未登录访问受保护页 → 重定向登录页
  useEffect(() => {
    if (route.name !== 'login' && !authed) navigate('/login');
  }, [route, authed]);

  let page: React.ReactNode;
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
    case 'gateway':
      page = <Gateway />;
      break;
    default:
      page = (
        <div className="page">
          <h2>未找到页面</h2>
          <p>路径 {route.path} 不存在。</p>
        </div>
      );
  }

  return (
    <div className="app">
      <header className="topbar">
        <div className="topbar-brand">AgentPlatform 控制台</div>
        {authed ? (
          <nav className="topbar-nav">
            {NAV_ITEMS.map((item) => (
              <a
                key={item.href}
                className={`topbar-link${isActive(route, item.href) ? ' active' : ''}`}
                href={`#${item.href}`}
              >
                {item.label}
              </a>
            ))}
            <button
              type="button"
              className="btn btn-ghost"
              onClick={() => {
                clearToken();
                navigate('/login');
              }}
            >
              登出
            </button>
          </nav>
        ) : null}
      </header>
      <main className="main">{page}</main>
    </div>
  );
}

function isActive(route: Route, href: string): boolean {
  const base = `/${href.split('/')[1]}`;
  const routeBase =
    route.name === 'containerDetail' ? '/containers' : route.name === 'notFound' ? '' : `/${route.name}`;
  return routeBase === base;
}
