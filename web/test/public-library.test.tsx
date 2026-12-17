// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act, type ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { expect, it, vi } from 'vitest';
import type * as OverlayMod from '@/components/Overlay';
import Instructions from '@/features/resources/instructions/Instructions';
import { MCPPanel } from '@/features/resources/mcp/MCPPanel';
import { ResourceWorkspace } from '@/features/resources/ResourceLibrary';
import type { PublicVersionSummary } from '@/features/resources/public-resources-api';

vi.mock('@/components/Overlay', async (original) => ({
  ...await original<typeof OverlayMod>(),
  Dialog: ({ title, children, onDismiss }: { title: string; children: ReactNode; onDismiss: () => void }) => <section role="dialog" aria-label={title}><button onClick={onDismiss}>关闭</button>{children}</section>,
}));

async function mountLibrary(admin = true, kind: PublicVersionSummary['kind'] = 'instruction') {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const current: PublicVersionSummary = {
    id: 'public-v2', resourceId: 'resource', kind, name: 'Shared fixture',
    authorId: 'author', author: 'Author', version: 2, sourceId: 'private-source',
    sourceRevision: 4, publishedAt: '2026-11-17T00:00:00Z', withdrawn: false, current: true, agent: 'codex',
  };
  const requests: Array<{ path: string; method: string; body?: unknown }> = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    requests.push({ path, method: init?.method ?? 'GET', ...(init?.body ? { body: JSON.parse(String(init.body)) } : {}) });
    if (path === `/v1/public-resources?kind=${kind}`) return Response.json({ items: [current] });
    if (path === '/v1/instructions') return Response.json({ items: [] });
    if (path === '/v1/public-resources/public-v2') return Response.json({
      ...current,
      ...(kind === 'instruction' ? { instruction: { id: current.id, name: current.name, agent: 'codex', revision: current.sourceRevision, content: 'Current publication content' } } : {}),
      ...(kind === 'mcp' ? { mcp: { id: current.id, name: current.name, revision: current.sourceRevision, enabled: true, transport: 'http', url: 'https://fixture.example' } } : {}),
      ...(kind === 'plugin' ? { plugin: { agent: 'codex', plugins: [{ id: 'fixture-plugin', name: 'Fixture Plugin' }] } } : {}),
    });
    if (path === '/v1/containers/fixture/public-resources/public-v2/preview') return Response.json({ confirmation: 'fixture-token' });
    if (path === '/v1/containers/fixture/public-resources/public-v2/apply') return Response.json({ status: 'completed' });
    if (path === '/v1/containers/fixture/plugins/codex') return Response.json({ plugins: [{ id: 'fixture-plugin', version: '1.2.3' }] });
    if (path === '/v1/public-resources/public-v2/withdraw' && init?.method === 'POST') return new Response(null, { status: 204 });
    throw new Error(`Unexpected request: ${path}`);
  }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['session'], admin ? { id: 'admin', admin } : { id: current.authorId, admin });
  client.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  client.setQueryData(['containers', 'injection-targets'], [{ id: 'fixture', name: 'Fixture environment', status: 'running', agents: ['codex'] }]);
  const router = createMemoryRouter([{ path: '/instructions', element: kind === 'instruction' ? <Instructions /> : <ResourceWorkspace kind={kind} actions={null}>{null}</ResourceWorkspace> }], {
    initialEntries: ['/instructions?view=shared&scope=management'],
  });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  await act(async () => { await delay(10); });
  const click = async (name: string) => {
    const button = [...host.querySelectorAll<HTMLButtonElement>('button')].find((item) => item.textContent?.trim().includes(name));
    if (!button) throw new Error(`Missing button ${name}`);
    await act(async () => button.click());
    await act(async () => { await delay(10); });
  };
  return {
    host, router, requests, click,
    async close() {
      await act(async () => root.unmount());
      router.dispose(); client.clear(); host.remove(); vi.unstubAllGlobals();
    },
  };
}

it('reads the current publication content without writing', async () => {
  const view = await mountLibrary(false);
  try {
    const buttons = [...view.host.querySelectorAll('button')].map((button) => button.textContent?.trim());
    expect(buttons).not.toContain('发布 / 更新资源');
    expect(buttons).not.toContain('下架');
    expect(buttons).toContain('复制');
    await view.click('Shared fixture');
    expect(view.host.querySelector('[role="dialog"]')?.textContent).toContain('Current publication content');
    expect(view.host.querySelector('[role="dialog"] textarea')).toBeNull();
    expect(view.requests.every((request) => request.method === 'GET')).toBe(true);
  } finally { await view.close(); }
});

it('retains management authority while opening, closing, and switching resource views', async () => {
  const view = await mountLibrary();
  try {
    expect(view.host.textContent).toContain('发布 / 更新资源');
    expect([...view.host.querySelectorAll('button')].some((button) => button.textContent?.trim() === '下架')).toBe(true);
    await view.click('Shared fixture');
    await view.click('关闭');
    expect(new URLSearchParams(view.router.state.location.search).has('version')).toBe(false);
    await view.click('我的用户指令');
    const params = new URLSearchParams(view.router.state.location.search);
    expect(params.has('view')).toBe(false);
    expect(params.get('scope')).toBe('management');
  } finally { await view.close(); }
});

it.each([
  ['mcp', '确认应用', { agents: ['codex'], reload: true, binding: {} }],
  ['instruction', '确认注入', { agent: 'codex', reload: true }],
  ['plugin', '确认应用', { agent: 'codex' }],
] as const)('applies shared %s in one confirmation with the supported refresh behavior', async (kind, label, request) => {
  const view = await mountLibrary(false, kind);
  try {
    await view.click('选用');
    await act(async () => {
      await vi.waitFor(() => expect(view.host.querySelector<HTMLButtonElement>('[aria-label="公共资源目标环境"]')?.disabled).toBe(false));
    });
    await act(async () => view.host.querySelector<HTMLButtonElement>('[aria-label="公共资源目标环境"]')!.click());
    const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((item) => item.textContent?.trim() === 'Fixture environment');
    expect(option).toBeDefined();
    await act(async () => option!.click());
    expect(view.requests.every(({ method }) => method === 'GET')).toBe(true);
    await view.click(label);
    const path = '/v1/containers/fixture/public-resources/public-v2';
    expect(view.requests.filter(({ method }) => method === 'POST')).toEqual([
      { path: `${path}/preview`, method: 'POST', body: request },
      { path: `${path}/apply`, method: 'POST', body: { ...request, confirmation: 'fixture-token' } },
    ]);
    if (kind === 'plugin') {
      await act(async () => {
        await vi.waitFor(() => expect(view.host.textContent).toContain('1.2.3'));
      });
    }
  } finally { await view.close(); }
});

it('offers copying but not direct application for a shared Skill', async () => {
  const view = await mountLibrary(false, 'skill');
  try {
    await act(async () => {
      await vi.waitFor(() => expect(view.host.textContent).toContain('Shared fixture'));
    });
    const buttons = [...view.host.querySelectorAll('button')].map((button) => button.textContent?.trim());
    expect(buttons).toContain('复制');
    expect(buttons).not.toContain('选用');
  } finally { await view.close(); }
});

it('keeps a public MCP selected for its Agent and confirms clear with zero matching sessions', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const source = { id: 'public-mcp-v2', name: 'Shared MCP fixture', revision: 2, transport: 'http', enabled: true };
  const path = '/v1/containers/fixture/mcp';
  const writes: { path: string; body: unknown }[] = [];
  let cleared = false;
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (init?.method === 'POST') {
      writes.push({ path: url, body: JSON.parse(String(init.body)) });
      if (url === `${path}/preview`) return Response.json({ agents: ['omp'], sourceIds: [], reload: true, sources: [], confirmation: 'clear-omp' });
      if (url === path) {
        cleared = true;
        return Response.json({ id: 'clear-operation' }, { status: 202 });
      }
    }
    if (url === '/v1/mcp-sources') return Response.json({ items: [] });
    if (url === '/v1/resident-agents') {
      return Response.json({
        items: [
          { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
          { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
        ],
      });
    }
    if (url === path) return Response.json({
      snapshot: { agents: { codex: [], omp: cleared ? [] : [source] } },
      operation: cleared ? {
        id: 'clear-operation', status: 'completed', agents: ['omp'], reload: true, delivery: { omp: 'succeeded' },
        native: { omp: { discovery: { status: 'succeeded' }, directories: [], sessions: [] } },
        connection: 'unknown', registration: 'unknown', adoption: 'unknown',
      } : { status: 'completed' },
    });
    if (url === `${path}/native`) return Response.json({ agents: { codex: { status: 'current', entries: [] }, omp: { status: 'current', entries: cleared ? [] : [{ name: source.id, source: 'platform', state: 'current', supported: true }] } } });
    throw new Error(`Unexpected request: ${url}`);
  });
  vi.stubGlobal('fetch', fetchMock);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const router = createMemoryRouter([{ path: '/', element: <MCPPanel id="fixture" running agents={['codex', 'omp']} /> }]);
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    const target = () => host.querySelector<HTMLButtonElement>('[aria-label="MCP 目标 Agent"]');
    await act(async () => {
      await vi.waitFor(() => expect(target()?.disabled).toBe(false));
    });
    const selectOption = async (trigger: HTMLButtonElement, label: string) => {
      await act(async () => trigger.click());
      const popup = document.getElementById(trigger.getAttribute('aria-controls') ?? '');
      const option = Array.from(popup?.querySelectorAll<HTMLElement>('[role="option"]') ?? [])
        .find((item) => item.textContent?.trim() === label);
      if (!option) throw new Error(`Missing option ${label}`);
      await act(async () => option.click());
    };
    await selectOption(target()!, 'OMP');
    expect(host.querySelector('[aria-label="现有 MCP 配置"]')?.textContent).toContain('团队共享 · 与接受快照一致');
    const selected = host.querySelector('[aria-label="选择 MCP"] [aria-label="Shared MCP fixture"]');
    expect(selected?.getAttribute('aria-pressed')).toBe('true');
    expect(selected?.textContent).toContain('团队共享');
    const clickText = async (selector: string, label: string) => {
      const element = [...document.querySelectorAll<HTMLElement>(selector)].find((item) => item.textContent?.trim() === label);
      if (!element) throw new Error(`Missing control ${label}`);
      await act(async () => element.click());
    };
    await act(async () => (selected as HTMLButtonElement).click());
    await clickText('button', '清空托管 MCP');
    expect(writes).toEqual([
      { path: `${path}/preview`, body: { agents: ['omp'], sourceIds: [], reload: true } },
      { path, body: { agents: ['omp'], sourceIds: [], reload: true, confirmation: 'clear-omp' } },
    ]);
    await act(async () => {
      await vi.waitFor(() => {
        const outcome = host.querySelector('[aria-label="本次应用结果"]');
        expect(outcome?.textContent).toContain('没有匹配的会话');
        expect(outcome?.textContent).toContain('原生采用 状态待确认');
      });
    });
  } finally {
    await act(async () => root.unmount());
    router.dispose(); client.clear(); host.remove(); vi.unstubAllGlobals();
  }
});

it('renders update button from inline publicCopyStatus with zero eager public-copy requests and lazily fetches on click', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  let updated = false;
  const requests: Array<{ path: string; method: string; body?: unknown }> = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET';
    requests.push({ path, method, ...(init?.body ? { body: JSON.parse(String(init.body)) } : {}) });
    if (path === '/v1/instructions') {
      return Response.json({
        items: [
          {
            id: 'ins-outdated',
            name: '团队规范副本',
            agent: 'codex',
            content: 'old content',
            revision: updated ? 2 : 1,
            publicCopyStatus: {
              copyOf: 'pub-res-1',
              appliedVersion: updated ? 2 : 1,
              updateAvailable: !updated,
              latestVersionId: 'public-v2',
              latestVersion: 2,
            },
          },
          {
            id: 'copy-current',
            name: '已最新副本',
            agent: 'codex',
            content: 'latest content',
            revision: 2,
            publicCopyStatus: {
              copyOf: 'pub-res-2',
              appliedVersion: 2,
              updateAvailable: false,
              latestVersionId: 'public-v2',
              latestVersion: 2,
            },
          },
        ],
      });
    }
    if (path === '/v1/public-copies/instruction/ins-outdated' && method === 'GET') {
      return Response.json({
        revision: updated ? 2 : 1,
        appliedVersion: updated ? 2 : 1,
        ...(updated
          ? {}
          : {
              update: {
                id: 'public-v2',
                resourceId: 'pub-res-1',
                kind: 'instruction',
                name: '团队规范',
                authorId: 'author',
                author: 'Author',
                version: 2,
                sourceId: 'src',
                sourceRevision: 2,
                publishedAt: '2026-12-01T00:00:00Z',
                withdrawn: false,
                current: true,
                instruction: { id: 'public-v2', name: '团队规范', agent: 'codex', revision: 2, content: 'new content' },
              },
            }),
      });
    }
    if (path === '/v1/public-copies/instruction/ins-outdated' && method === 'POST') {
      updated = true;
      return new Response(null, { status: 204 });
    }
    throw new Error(`Unexpected request: ${method} ${path}`);
  }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(['session'], { id: 'user-1', admin: false });
  const router = createMemoryRouter([{ path: '/instructions', element: <Instructions /> }], {
    initialEntries: ['/instructions'],
  });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    await vi.waitFor(async () => {
      await act(async () => { await delay(10); });
      expect(host.textContent).toContain('团队规范副本');
    });
    // Zero eager GET /v1/public-copies/... requests on mount!
    expect(requests.filter((r) => r.path.startsWith('/v1/public-copies/'))).toEqual([]);
    const updateButtons = [...host.querySelectorAll<HTMLButtonElement>('button')].filter((b) => b.textContent?.trim() === '更新');
    expect(updateButtons).toHaveLength(1);
    expect(updateButtons[0].getAttribute('aria-label')).toBe('更新 · 团队规范副本');

    // Clicking 更新 lazily fetches GET /v1/public-copies/instruction/ins-outdated
    await act(async () => updateButtons[0].click());
    await vi.waitFor(async () => {
      await act(async () => { await delay(10); });
      expect(host.querySelector('[role="dialog"]')?.textContent).toContain('new content');
    });
    expect(requests.filter((r) => r.method === 'GET' && r.path.startsWith('/v1/public-copies/'))).toEqual([
      { path: '/v1/public-copies/instruction/ins-outdated', method: 'GET' },
    ]);

    // Confirming submits POST and invalidates ['instructions'] so publicCopyStatus refreshes
    const confirmButton = [...host.querySelectorAll<HTMLButtonElement>('[role="dialog"] button')].find(
      (b) => b.textContent?.trim() === '确认覆盖并更新',
    )!;
    await act(async () => confirmButton.click());
    await vi.waitFor(async () => {
      await act(async () => { await delay(10); });
      expect(host.querySelector('[role="dialog"]')?.textContent).toContain('私人副本已更新');
    });
    expect(requests.filter((r) => r.method === 'POST')).toEqual([
      {
        path: '/v1/public-copies/instruction/ins-outdated',
        method: 'POST',
        body: { revision: 1, versionId: 'public-v2', confirmed: true, binding: {} },
      },
    ]);
    // Parent list query was invalidated and refetched, with NO redundant post-update GET /v1/public-copies/...
    expect(requests.filter((r) => r.method === 'GET' && r.path === '/v1/instructions').length).toBeGreaterThanOrEqual(2);
    expect(requests.filter((r) => r.method === 'GET' && r.path.startsWith('/v1/public-copies/'))).toHaveLength(1);
    // Update button is gone once refreshed publicCopyStatus has updateAvailable: false
    expect([...host.querySelectorAll<HTMLButtonElement>('button')].filter((b) => b.textContent?.trim() === '更新')).toHaveLength(0);
  } finally {
    await act(async () => root.unmount());
    router.dispose(); client.clear(); host.remove(); vi.unstubAllGlobals();
  }
});

it('shows clear fallback message and refreshes list when lazy public copy check finds update withdrawn', async () => {
  let listCalls = 0;
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
    if (path === '/v1/instructions') {
      listCalls += 1;
      return Response.json({
        items: [
          {
            id: 'ins-withdrawn',
            name: '已下架新版副本',
            agent: 'codex',
            revision: 1,
            content: 'old',
            publicCopyStatus: { copyOf: 'public-v1', appliedVersion: 1, updateAvailable: listCalls === 1 },
          },
        ],
      });
    }
    if (path === '/v1/public-copies/instruction/ins-withdrawn') {
      return Response.json({ revision: 1, appliedVersion: 1 });
    }
    throw new Error(`Unexpected request: ${path}`);
  }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(['session'], { id: 'user-1', admin: false });
  const router = createMemoryRouter([{ path: '/instructions', element: <Instructions /> }], {
    initialEntries: ['/instructions'],
  });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    await vi.waitFor(async () => {
      await act(async () => { await delay(10); });
      expect(host.textContent).toContain('已下架新版副本');
    });
    const updateBtn = [...host.querySelectorAll<HTMLButtonElement>('button')].find((b) => b.textContent?.trim() === '更新')!;
    await act(async () => updateBtn.click());
    await vi.waitFor(async () => {
      await act(async () => { await delay(10); });
      expect(host.querySelector('[role="dialog"]')?.textContent).toContain('当前已是最新版本，或新版公共资源已下架');
    });
    expect(listCalls).toBeGreaterThanOrEqual(2);
  } finally {
    await act(async () => root.unmount());
    router.dispose(); client.clear(); host.remove(); vi.unstubAllGlobals();
  }
});

it('requires confirming in ConfirmDialog before withdrawing a shared resource', async () => {
  const view = await mountLibrary(true, 'instruction');
  try {
    const clickDoc = async (label: string) => {
      const btn = [...document.querySelectorAll<HTMLButtonElement>('button')].find((el) => el.textContent?.trim() === label);
      if (!btn) throw new Error(`Missing button ${label}`);
      await act(async () => { btn.click(); await delay(10); });
    };
    await view.click('下架');
    expect(view.requests.filter((r) => r.method === 'POST')).toEqual([]);
    expect(document.body.textContent).toContain('下架「Shared fixture」？');

    await clickDoc('取消');
    expect(view.requests.filter((r) => r.method === 'POST')).toEqual([]);

    await view.click('下架');
    await clickDoc('确认下架');
    expect(view.requests.filter((r) => r.method === 'POST')).toEqual([
      { path: '/v1/public-resources/public-v2/withdraw', method: 'POST', body: {} },
    ]);
  } finally { await view.close(); }
});
