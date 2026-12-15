// @vitest-environment jsdom
import { act, StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { QueryClientProvider, useQuery } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { getSession } from '@/api/auth';
import { apiDelete, apiGet, apiSend, authedFetch, setAdminSession } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { useAssemblyFeedback } from '@/app/AssemblyFeedback';
import { SessionGate } from '@/app/Shell';
import Login from '@/features/auth/Login';
import { slugifyId } from '@/lib/slug';
import { clickElement, createTestQueryClient, findButton, flush, mountRoute } from './harness';

let cleanup: (() => Promise<void>) | null = null;

function installMatchMedia() {
  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    configurable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: false,
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  });
}

beforeEach(() => {
  window.sessionStorage.clear();
  window.localStorage.clear();
  window.location.hash = '';
  setAdminSession(false);
  installMatchMedia();
});

afterEach(async () => {
  if (cleanup) {
    await cleanup();
    cleanup = null;
  }
  setAdminSession(false);
  window.location.hash = '';
  window.sessionStorage.clear();
  window.localStorage.clear();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it('guards authedFetch management headers and workerId injection by admin session and exact /v1/containers path', async () => {
  const calls: Array<{ path: string; method?: string; context: string | null }> = [];
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      calls.push({
        path,
        method: init?.method,
        context: new Headers(init?.headers).get('X-AP-Context'),
      });
      return new Response(null, { status: 204 });
    }),
  );

  // Non-admin session on ?scope=management must NOT inject management header or workerId
  window.location.hash = '#/environments/env-1?scope=management';
  setAdminSession(false);
  await authedFetch('/v1/agent-runs');
  expect(calls.at(-1)).toEqual({ path: '/v1/agent-runs', method: undefined, context: null });

  // Explicit { scope: 'management' } works without Shell/admin session (tests & background watchers)
  await authedFetch('/v1/agent-runs', { scope: 'management' });
  expect(calls.at(-1)).toEqual({
    path: '/v1/agent-runs?workerId=env-1',
    method: undefined,
    context: 'management',
  });

  // Admin session on ?scope=management injects workerId ONLY for non-container GET endpoints
  setAdminSession(true);
  await authedFetch('/v1/agent-runs?cursor=c1');
  expect(calls.at(-1)).toEqual({
    path: '/v1/agent-runs?cursor=c1&workerId=env-1',
    method: undefined,
    context: 'management',
  });

  // /v1/containers and /v1/containers?... and /v1/containers/:id/... must NEVER receive workerId
  await authedFetch('/v1/containers');
  expect(calls.at(-1)).toEqual({ path: '/v1/containers', method: undefined, context: 'management' });

  await authedFetch('/v1/containers?page_size=25');
  expect(calls.at(-1)).toEqual({
    path: '/v1/containers?page_size=25',
    method: undefined,
    context: 'management',
  });

  await authedFetch('/v1/containers/env-1/logs?tail=200');
  expect(calls.at(-1)).toEqual({
    path: '/v1/containers/env-1/logs?tail=200',
    method: undefined,
    context: 'management',
  });

  // Non-GET requests never receive workerId; explicit owned scope suppresses management header
  await authedFetch('/v1/agent-runs', { method: 'POST' });
  expect(calls.at(-1)).toEqual({ path: '/v1/agent-runs', method: 'POST', context: 'management' });

  await authedFetch('/v1/agent-runs', { scope: 'owned' });
  expect(calls.at(-1)).toEqual({ path: '/v1/agent-runs', method: undefined, context: null });
});

it('provides apiGet, apiSend (JSON & 204), and apiDelete helpers with network error normalization', async () => {
  const seen: Array<{ path: string; method?: string; contentType: string | null; body?: string }> = [];
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      seen.push({
        path,
        method: init?.method,
        contentType: new Headers(init?.headers).get('Content-Type'),
        body: init?.body ? String(init.body) : undefined,
      });
      if (path === '/v1/get-ok') return Response.json({ ok: true });
      if (path === '/v1/send-json') return Response.json({ saved: 1 });
      if (path === '/v1/send-204' || path === '/v1/del-204') return new Response(null, { status: 204 });
      throw new TypeError('offline');
    }),
  );

  expect(await apiGet<{ ok: boolean }>('/v1/get-ok')).toEqual({ ok: true });
  expect(await apiSend<{ saved: number }>('/v1/send-json', 'POST', { name: 'a' })).toEqual({ saved: 1 });
  expect(await apiSend<void>('/v1/send-204', 'POST', { name: 'b' })).toBeUndefined();
  await apiDelete('/v1/del-204');
  await expect(apiGet('/v1/boom')).rejects.toMatchObject({ status: 0, message: expect.stringContaining('offline') });

  expect(seen[1]).toEqual({
    path: '/v1/send-json',
    method: 'POST',
    contentType: 'application/json',
    body: '{"name":"a"}',
  });
  expect(seen[3]).toEqual({ path: '/v1/del-204', method: 'DELETE', contentType: null, body: undefined });
});

it('isolates AssemblyFeedback sessionStorage across owned and management scope switches in Shell', async () => {
  const ownedKey = 'ap-activity:u-admin:owned';
  const managementKey = 'ap-activity:u-admin:management';
  window.sessionStorage.setItem(
    managementKey,
    JSON.stringify([
      {
        kind: 'mcp',
        workerId: 'env-mgmt',
        workerName: 'other-user-env',
        operationId: 'op-mgmt-1',
        scope: 'management',
        startedAt: Date.now(),
        managedByCaller: true,
        outcome: { status: 'failed', reason: '管理视图记录' },
        toastDismissed: true,
      },
    ]),
  );

  function ScopeProbe() {
    const feedback = useAssemblyFeedback();
    return (
      <button
        type="button"
        onClick={() =>
          feedback.report({
            kind: 'instructions',
            workerId: 'env-own',
            workerName: 'my-env',
            operationId: 'op-own-1',
            outcome: { status: 'failed', reason: '个人视图记录' },
          })
        }
      >
        add-owned
      </button>
    );
  }

  const client = createTestQueryClient();
  client.setQueryData(['session'], {
    id: 'u-admin',
    username: 'admin',
    admin: true,
    enabled: true,
    mustChangePassword: false,
  });

  const app = await mountRoute(null, {
    client,
    initialEntries: ['/environments'],
    routes: [
      {
        element: <SessionGate />,
        children: [{ path: '/environments', element: <ScopeProbe /> }],
      },
    ],
  });
  cleanup = app.unmount;

  await clickElement(findButton('add-owned', app.host));
  expect(window.sessionStorage.getItem(ownedKey)).toContain('op-own-1');
  expect(window.sessionStorage.getItem(managementKey)).toContain('op-mgmt-1');

  // Switch to management scope: AssemblyFeedback stays mounted and switches visible partition without clobbering either scope
  await act(async () => {
    await app.router.navigate('/environments?scope=management');
  });
  await flush();

  expect(window.sessionStorage.getItem(managementKey)).toContain('op-mgmt-1');
  expect(window.sessionStorage.getItem(managementKey)).not.toContain('op-own-1');
  expect(window.sessionStorage.getItem(ownedKey)).toContain('op-own-1');
  expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('失败 1');
});

it('keeps background management Watch alive across scope switches without polluting owned UI or cache, and maps partial instructions accurately', async () => {
  const ownedKey = 'ap-activity:u-admin:owned';
  const managementKey = 'ap-activity:u-admin:management';
  const fetchCalls: Array<{ path: string; context: string | null }> = [];
  let resolvePoll: ((res: Response) => void) | null = null;
  const pollStarted = new Promise<void>((resolve) => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
        const context = new Headers(init?.headers).get('X-AP-Context');
        fetchCalls.push({ path, context });
        if (path === '/v1/containers/env-mgmt/instructions') {
          resolve();
          return new Promise<Response>((res) => {
            resolvePoll = res;
          });
        }
        throw new Error(`Unexpected request: ${path}`);
      }),
    );
  });

  const ownedQuerySpy = vi.fn(async () => ({ items: [] }));

  function TrackScopeProbe() {
    const feedback = useAssemblyFeedback();
    useQuery({
      queryKey: queryKeys.resources.workerInstructions('env-mgmt'),
      queryFn: ownedQuerySpy,
      enabled: feedback.scope === 'owned',
      staleTime: Infinity,
    });
    return (
      <div>
        <button
          type="button"
          onClick={() =>
            feedback.track({
              kind: 'instructions',
              workerId: 'env-mgmt',
              workerName: 'other-user-env',
              operationId: 'op-mgmt-poll',
              label: 'Codex 用户指令',
            })
          }
        >
          track-mgmt
        </button>
        <button
          type="button"
          onClick={() =>
            feedback.track({
              kind: 'instructions',
              workerId: 'env-mgmt',
              workerName: 'other-user-env',
              operationId: '   ',
              label: '空 ID 操作',
            })
          }
        >
          track-empty
        </button>
      </div>
    );
  }

  const client = createTestQueryClient();
  client.setQueryData(['session'], {
    id: 'u-admin',
    username: 'admin',
    admin: true,
    enabled: true,
    mustChangePassword: false,
  });

  const app = await mountRoute(null, {
    client,
    initialEntries: ['/environments?scope=management'],
    routes: [
      {
        element: <SessionGate />,
        children: [{ path: '/environments', element: <TrackScopeProbe /> }],
      },
    ],
  });
  cleanup = app.unmount;

  // Empty operationId must be ignored without mounting Watch
  await clickElement(findButton('track-empty', app.host));
  expect(app.host.querySelector('.assembly-notices')).toBeNull();
  expect(fetchCalls).toHaveLength(0);

  // Start tracked poll under management scope
  await clickElement(findButton('track-mgmt', app.host));
  await pollStarted;
  expect(fetchCalls).toEqual([{ path: '/v1/containers/env-mgmt/instructions', context: 'management' }]);

  // Navigate to owned scope while poll is still in-flight
  await act(async () => {
    await app.router.navigate('/environments');
  });
  await flush();
  expect(ownedQuerySpy).toHaveBeenCalledTimes(1);
  expect(app.host.querySelector('.assembly-notices')).toBeNull();

  // Resolve in-flight management poll with partial status despite file === 'succeeded' (F3 + F7)
  await act(async () => {
    resolvePoll!(
      Response.json({
        items: [{ id: 'op-mgmt-poll', status: 'partial', file: 'succeeded', reload: false }],
      }),
    );
  });
  await vi.waitFor(() => {
    expect(window.sessionStorage.getItem(managementKey)).toContain('"status":"partial"');
  });

  // Owned UI, owned storage, and owned pageClient query cache must remain clean
  expect(app.host.querySelector('.assembly-notices')).toBeNull();
  expect(window.sessionStorage.getItem(ownedKey)).toBeNull();
  expect(ownedQuerySpy).toHaveBeenCalledTimes(1);

  // Switch back to management scope: partial status & non-skills fallback copy are shown
  await act(async () => {
    await app.router.navigate('/environments?scope=management');
  });
  await flush();
  expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('待确认 1');
  await clickElement(app.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  const panelText = app.host.querySelector('.activity-panel')?.textContent ?? '';
  expect(panelText).toContain('部分结果待核实');
  expect(panelText).toContain('操作结果待核实。');
  expect(panelText).not.toContain('目录写入结果未知。');
});

it('preserves pre-seeded session cache in Shell under React StrictMode without extra /v1/auth/session fetches', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const fetchSpy = vi.fn(async () => Response.json({ error: 'unexpected fetch' }, { status: 500 }));
  vi.stubGlobal('fetch', fetchSpy);

  const user = {
    id: 'u-strict',
    username: 'strict-admin',
    admin: true,
    enabled: true,
    mustChangePassword: false,
  };

  function SessionConsumer() {
    const session = useQuery({
      queryKey: queryKeys.session(),
      queryFn: getSession,
      staleTime: Infinity,
    });
    return <div data-testid="strict-user">{session.data?.username ?? 'missing'}</div>;
  }

  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  const client = createTestQueryClient();
  client.setQueryData(['session'], user);
  const router = createMemoryRouter(
    [
      {
        element: <SessionGate />,
        children: [{ path: '/environments', element: <SessionConsumer /> }],
      },
    ],
    { initialEntries: ['/environments'] },
  );

  cleanup = async () => {
    await act(async () => root.unmount());
    router.dispose();
    client.clear();
    host.remove();
  };

  await act(async () => {
    root.render(
      <StrictMode>
        <QueryClientProvider client={client}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </StrictMode>,
    );
  });
  await flush();

  expect(host.querySelector('[data-testid="strict-user"]')?.textContent).toBe('strict-admin');
  expect(fetchSpy).not.toHaveBeenCalled();
});

it('slugifyId never emits a trailing hyphen when slicing at 44 characters', () => {
  const id = slugifyId(`${'a'.repeat(43)} b`, 'codex');
  expect(id.endsWith('-')).toBe(false);
  expect(id).toBe('a'.repeat(43));
  expect(id).toMatch(/^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$/);
});

it('locks users with mustChangePassword onto /account in both SessionGate and Login', async () => {
  const lockedUser = {
    id: 'u-temp',
    username: 'new.user',
    admin: false,
    enabled: true,
    mustChangePassword: true,
  };

  // 1) SessionGate redirects /environments -> /account and hides non-account nav links
  const client1 = createTestQueryClient();
  client1.setQueryData(['session'], lockedUser);
  const app1 = await mountRoute(null, {
    client: client1,
    initialEntries: ['/environments'],
    routes: [
      {
        element: <SessionGate />,
        children: [
          { path: '/environments', element: <div>ENV_PAGE</div> },
          { path: '/account', element: <div>ACCOUNT_PAGE</div> },
        ],
      },
    ],
  });
  expect(app1.router.state.location.pathname).toBe('/account');
  expect(app1.host.textContent).toContain('ACCOUNT_PAGE');
  expect(app1.host.textContent).not.toContain('ENV_PAGE');
  const navPaths = [...app1.host.querySelectorAll<HTMLAnchorElement>('.sidebar-nav a')].map((a) =>
    a.getAttribute('href'),
  );
  expect(navPaths).toEqual(['/account']);
  await app1.unmount();

  // 2) Login redirects an authenticated mustChangePassword user directly to /account
  const client2 = createTestQueryClient();
  client2.setQueryData(['session'], lockedUser);
  const app2 = await mountRoute(null, {
    client: client2,
    initialEntries: ['/login'],
    routes: [
      { path: '/login', element: <Login /> },
      { path: '/account', element: <div>ACCOUNT_LOCKED</div> },
      { path: '/environments', element: <div>ENV_PAGE</div> },
    ],
  });
  cleanup = app2.unmount;
  expect(app2.router.state.location.pathname).toBe('/account');
  expect(app2.host.textContent).toContain('ACCOUNT_LOCKED');
});
