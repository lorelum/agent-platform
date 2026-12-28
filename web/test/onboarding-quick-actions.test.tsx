// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import Containers from '@/features/environments/Containers';
import { PaseoQuickConnectCard } from '@/features/environments/ConnectionInfo';
import { formatPaseoConnectionUrl } from '@/features/environments/native-login';
import { ResourceWorkspace } from '@/features/resources/ResourceLibrary';
import { slugifyId } from '@/lib/slug';
import { clickElement, createTestQueryClient, findButton, flush, mountRoute } from './harness';

let cleanup: (() => Promise<void>) | null = null;

afterEach(async () => {
  if (cleanup) {
    await cleanup();
    cleanup = null;
  }
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it('formats Paseo Desktop tcp:// connection URLs accurately', () => {
  expect(formatPaseoConnectionUrl('https://example.com:6767', '666')).toBe(
    'tcp://example.com:6767?ssl=true&password=666',
  );
  expect(formatPaseoConnectionUrl('http://worker.local', 'a&b=c')).toBe(
    'tcp://worker.local:80?ssl=false&password=a%26b%3Dc',
  );
  expect(formatPaseoConnectionUrl(undefined, '666')).toBeNull();
  expect(formatPaseoConnectionUrl('https://example.com:6767', '')).toBeNull();
});

it('generates valid slug IDs for both ASCII and Chinese names', () => {
  expect(slugifyId('OpenAI Primary 2026', 'codex')).toBe('openai-primary-2026');
  expect(slugifyId('团队默认目录', 'codex')).toMatch(/^codex-[a-z0-9]+$/);
});

it('copies Paseo tcp:// connection URL directly from the environment list row', async () => {
  const writeText = vi.fn(async (_text: string) => {});
  vi.stubGlobal(
    'navigator',
    new Proxy(navigator, {
      get: (target, key) => (key === 'clipboard' ? { writeText } : Reflect.get(target, key, target)),
    }),
  );
  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'u1', username: 'dev', admin: false });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path.startsWith('/v1/containers?')) {
        return Response.json({
          items: [{ id: 'env-1', name: 'Core Dev', status: 'running', agents: ['codex'], ownerUserId: 'u1' }],
          next_page_token: '',
        });
      }
      if (path === '/v1/containers/env-1/connection') {
        return Response.json({ url: 'https://example.com:6767', password: '666' });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const app = await mountRoute(null, {
    client,
    withToast: true,
    routes: [
      { path: '/environments', element: <Containers /> },
      { path: '/environments/:id', element: <div>Environment detail page</div> },
    ],
    initialEntries: ['/environments'],
  });
  cleanup = app.unmount;
  await flush();

  // Clicking the inner SVG of CopyButton must copy ID without navigating to detail
  const copyIdSvg = app.host.querySelector<SVGElement>('[aria-label="复制环境 ID"] svg')!;
  expect(copyIdSvg).not.toBeNull();
  copyIdSvg.dispatchEvent(new MouseEvent('click', { bubbles: true }));
  await flush();
  expect(app.router.state.location.pathname).toBe('/environments');
  expect(writeText).toHaveBeenCalledWith('env-1');

  await clickElement(findButton('复制 Paseo 链接', app.host));
  await vi.waitFor(() => {
    expect(writeText).toHaveBeenCalledWith('tcp://example.com:6767?ssl=true&password=666');
  });
  expect(app.router.state.location.pathname).toBe('/environments');

  // Clicking an empty cell in the row navigates to detail
  const statusCell = app.host.querySelector<HTMLElement>('tbody tr td:nth-child(3)')!;
  await clickElement(statusCell);
  await flush();
  expect(app.router.state.location.pathname).toBe('/environments/env-1');
});

it('renders the 3-step launchpad when user has no environments and creates default Codex catalog in one click', async () => {
  let createdProfile: Record<string, unknown> | null = null;
  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'u1', username: 'newcomer', admin: false });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      if (path.startsWith('/v1/containers?')) return Response.json({ items: [], next_page_token: '' });
      if (path === '/v1/github-configs') {
        return Response.json({
          items: [{ id: 'gh-1', name: 'GitHub', login: 'newdev', credentialAvailable: true, workers: [] }],
        });
      }
      if (path.startsWith('/v1/model-bindings')) {
        return Response.json({ activeAlias: 'openai-primary', groups: [{ alias: 'openai-primary' }] });
      }
      if (path === '/v1/catalog/profiles' && init?.method === 'POST') {
        createdProfile = JSON.parse(String(init.body));
        return Response.json(createdProfile, { status: 201 });
      }
      if (path.startsWith('/v1/catalog/profiles')) {
        return Response.json({ items: createdProfile ? [createdProfile] : [] });
      }
      if (path === '/v1/omp-configs') return Response.json({ items: [] });
      if (path.startsWith('/v1/provided-models')) {
        return Response.json({ models: [{ id: 'gpt-5.3-codex' }] });
      }
      if (path.startsWith('/v1/public-resources?kind=skill')) {
        return Response.json({
          items: [
            {
              id: 'pub-skill-1',
              resourceId: 'res-1',
              kind: 'skill',
              name: '代码审查流',
              author: 'platform',
              version: 2,
              current: true,
              withdrawn: false,
              publishedAt: '2026-12-01T00:00:00Z',
            },
          ],
        });
      }
      if (path.startsWith('/v1/public-resources')) {
        return Response.json({ items: [] });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const app = await mountRoute(<Containers />, { client, withToast: true });
  cleanup = app.unmount;

  await vi.waitFor(() => {
    expect(app.host.textContent).toContain('3 步启动你的第一个常驻环境');
    expect(app.host.textContent).toContain('@newdev');
    expect(app.host.textContent).toContain('代码审查流');
  });
  // Empty toolbar must stay hidden while Launchpad is shown
  expect(app.host.querySelector('[role="search"]')).toBeNull();
  // Clicking a shared highlight card must navigate to the shared list with highlight param (not detail page)
  const sharedLink = app.host.querySelector<HTMLAnchorElement>('a.launchpad-shared-card');
  expect(sharedLink?.getAttribute('href')).toBe('/skills?view=shared&highlight=pub-skill-1');

  await clickElement(findButton('一键生成配置', app.host));
  await vi.waitFor(() => {
    expect(createdProfile).not.toBeNull();
    expect(app.host.textContent).toContain('openai-primary 默认目录');
  });
});

it('shows admin guidance in launchpad step 2 when no gateway upstream is configured', async () => {
  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'u1', username: 'newcomer', admin: false });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path.startsWith('/v1/containers?')) return Response.json({ items: [], next_page_token: '' });
      if (path === '/v1/github-configs') return Response.json({ items: [] });
      if (path.startsWith('/v1/model-bindings')) return Response.json({ activeAlias: null, groups: [] });
      if (path.startsWith('/v1/catalog/profiles')) return Response.json({ items: [] });
      if (path === '/v1/omp-configs') return Response.json({ items: [] });
      if (path.startsWith('/v1/public-resources')) return Response.json({ items: [] });
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const app = await mountRoute(<Containers />, { client, withToast: true });
  cleanup = app.unmount;

  await vi.waitFor(() => {
    expect(app.host.textContent).toContain('待管理员配置');
    expect(app.host.textContent).toContain('请联系管理员');
  });
});

it('shows admin initialization alert on launchpad when candidate or gateway is missing', async () => {
  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'admin-1', username: 'admin', admin: true });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path.startsWith('/v1/containers?')) return Response.json({ items: [], next_page_token: '' });
      if (path === '/v1/resident-candidate') return Response.json({ error: { code: 'MODEL_UNAVAILABLE', message: 'resident candidate is unavailable' } }, { status: 422 });
      if (path === '/v1/github-configs') return Response.json({ items: [] });
      if (path.startsWith('/v1/model-bindings')) return Response.json({ activeAlias: null, groups: [] });
      if (path.startsWith('/v1/catalog/profiles')) return Response.json({ items: [] });
      if (path === '/v1/omp-configs') return Response.json({ items: [] });
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const app = await mountRoute(<Containers />, { client, withToast: true });
  cleanup = app.unmount;

  await vi.waitFor(() => {
    expect(app.host.textContent).toContain('平台尚未完成基础初始化');
    expect(app.host.textContent).toContain('前往运行资产');
    expect(app.host.textContent).toContain('前往模型网关');
  });
  expect(app.host.querySelector('[aria-label="团队共享能力精选"]')).toBeNull();
});

it('reuses pending GitHub configId from Launchpad inline authorization', async () => {
  let authPayload: Record<string, unknown> | null = null;
  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'u1', username: 'newcomer', admin: false });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      if (path.startsWith('/v1/containers?')) return Response.json({ items: [], next_page_token: '' });
      if (path === '/v1/github-configs') {
        return Response.json({
          items: [{ id: 'gh-pending-9', name: '默认 GitHub', login: '', accountId: 0, credentialAvailable: false, workers: [] }],
        });
      }
      if (path.startsWith('/v1/model-bindings')) return Response.json({ activeAlias: null, groups: [] });
      if (path.startsWith('/v1/catalog/profiles')) return Response.json({ items: [] });
      if (path === '/v1/omp-configs') return Response.json({ items: [] });
      if (path.startsWith('/v1/public-resources')) return Response.json({ items: [] });
      if (path.startsWith('/v1/github-authorizations/') && init?.method === 'PUT') {
        authPayload = JSON.parse(String(init.body));
        return Response.json({ id: 'attempt-lp', configId: 'gh-pending-9', state: 'waiting' });
      }
      if (path.startsWith('/v1/github-authorizations/') && (!init?.method || init.method === 'GET')) {
        return Response.json({ id: 'attempt-lp', configId: 'gh-pending-9', state: 'waiting' });
      }
      if (path.startsWith('/v1/github-authorizations/') && init?.method === 'DELETE') {
        return Response.json({ id: 'attempt-lp', configId: 'gh-pending-9', state: 'cancelled' });
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const app = await mountRoute(<Containers />, { client, withToast: true });
  cleanup = app.unmount;
  await vi.waitFor(() => expect(app.host.textContent).toContain('立即授权'));
  await clickElement(findButton('立即授权', app.host));
  await clickElement(findButton('网页授权', document));
  await vi.waitFor(() => expect(authPayload).toEqual({ configId: 'gh-pending-9' }));
});

it('expands manual params in ConnectionDialog, falls back on clipboard failure, and scopes dismiss key per user', async () => {
  window.localStorage.clear();
  const writeText = vi.fn(async () => {
    throw new Error('clipboard blocked');
  });
  vi.stubGlobal(
    'navigator',
    new Proxy(navigator, {
      get: (target, key) => (key === 'clipboard' ? { writeText } : Reflect.get(target, key, target)),
    }),
  );
  let connectionFetches = 0;
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path === '/v1/containers/env-1/connection') {
        connectionFetches += 1;
        return Response.json({ url: 'https://example.internal:6767', password: 'secret-pass' });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'user-a', username: 'alice', admin: false });
  const app = await mountRoute(<PaseoQuickConnectCard id="env-1" name="Dev Env" />, { client, withToast: true });
  cleanup = app.unmount;

  // Clipboard failure opens ConnectionDialog fallback without re-fetching /connection
  await clickElement(findButton('一键复制 Paseo 链接', app.host));
  await vi.waitFor(() => expect(document.body.textContent).toContain('连接 Paseo Desktop'));
  expect(connectionFetches).toBe(1);
  await clickElement(findButton('关闭', document));

  // Clicking "手动参数" opens ConnectionDialog with manual disclosure already expanded
  await clickElement(findButton('手动参数', app.host));
  await vi.waitFor(() => expect(document.querySelector<HTMLInputElement>('#connection-password')?.value).toBe('secret-pass'));
  expect(document.querySelector('.disclosure')?.getAttribute('data-open')).toBe('true');
  expect(document.querySelector('.disclosure-trigger')?.getAttribute('aria-expanded')).toBe('true');
  await clickElement(findButton('关闭', document));

  // Dismiss persists under user-scoped key
  await clickElement(findButton('收起', app.host));
  expect(window.localStorage.getItem('ap-paseo-connect-guide-dismissed:user-a')).toBe('1');
  expect(window.localStorage.getItem('ap-paseo-connect-guide-dismissed')).toBeNull();
});

it('decouples clearing highlight from permanently dismissing SharedUsageGuide and clears highlight on tab switch', async () => {
  window.localStorage.clear();
  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'user-b', username: 'bob', admin: false });
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path.startsWith('/v1/public-resources?kind=mcp')) {
        return Response.json({
          items: [
            {
              id: 'pub-mcp-1',
              resourceId: 'res-mcp-1',
              kind: 'mcp',
              name: 'Doc Search',
              author: 'platform',
              version: 1,
              current: true,
              withdrawn: false,
              publishedAt: '2026-12-01T00:00:00Z',
            },
          ],
        });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const app = await mountRoute(null, {
    client,
    withToast: true,
    routes: [
      {
        path: '/mcp',
        element: (
          <ResourceWorkspace kind="mcp" actions={null}>
            <div>Mine content</div>
          </ResourceWorkspace>
        ),
      },
    ],
    initialEntries: ['/mcp?view=shared&highlight=pub-mcp-1'],
  });
  cleanup = app.unmount;

  await vi.waitFor(() => expect(app.host.textContent).toContain('已为你定位「Doc Search」'));

  // Clicking "清除定位" clears highlight param without persisting permanent dismissal
  await clickElement(findButton('清除定位', app.host));
  await vi.waitFor(() => expect(app.router.state.location.search).not.toContain('highlight='));
  expect(window.localStorage.getItem('ap-shared-guide-dismissed:user-b')).toBeNull();
  expect(app.host.textContent).toContain('如何使用团队共享MCP');

  // Re-open with highlight and switch tab -> highlight must be stripped from URL
  await app.router.navigate('/mcp?view=shared&highlight=pub-mcp-1');
  await flush();
  await clickElement(findButton('我的MCP', app.host));
  expect(app.router.state.location.search).not.toContain('highlight=');
});
