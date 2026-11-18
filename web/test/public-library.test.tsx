// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act, type ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { expect, it, vi } from 'vitest';
import type * as UI from '../src/shared/ui';
import Instructions from '../src/features/assembly/Instructions';
import type { PublicVersionSummary } from '../src/features/assembly/public-resources-api';

vi.mock('../src/shared/ui', async (original) => ({
  ...await original<typeof UI>(),
  Dialog: ({ title, children, onDismiss }: { title: string; children: ReactNode; onDismiss: () => void }) => <section role="dialog" aria-label={title}><button onClick={onDismiss}>关闭</button>{children}</section>,
}));

async function mountLibrary(admin = true) {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const current: PublicVersionSummary = {
    id: 'public-v2', resourceId: 'resource', kind: 'instruction', name: 'Shared fixture',
    authorId: 'author', author: 'Author', version: 2, sourceId: 'private-source',
    sourceRevision: 4, publishedAt: '2026-11-17T00:00:00Z', withdrawn: false, current: true, agent: 'codex',
  };
  const requests: Array<{ path: string; method: string }> = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    requests.push({ path, method: init?.method ?? 'GET' });
    if (path === '/v1/public-resources?kind=instruction') return Response.json({ items: [current] });
    if (path === '/v1/instructions') return Response.json({ items: [] });
    if (path === '/v1/public-resources/public-v2') return Response.json({ ...current, instruction: { id: current.id, name: current.name, agent: 'codex', revision: current.sourceRevision, content: 'Current publication content' } });
    throw new Error(`Unexpected request: ${path}`);
  }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['session'], admin ? { id: 'admin', admin } : { id: current.authorId, admin });
  const router = createMemoryRouter([{ path: '/instructions', element: <Instructions /> }], {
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
    expect(view.host.querySelector('textarea')?.value).toBe('Current publication content');
    expect(view.requests.every((request) => request.method === 'GET')).toBe(true);
  } finally { await view.close(); }
});

it('retains management authority while opening, closing, and switching resource views', async () => {
  const view = await mountLibrary();
  try {
    expect(view.host.textContent).toContain('发布 / 更新资源');
    expect([...view.host.querySelectorAll('button')].some((button) => button.textContent?.trim() === '下架')).toBe(true);
    await view.click('Shared fixture');
    expect(new URLSearchParams(view.router.state.location.search).get('scope')).toBe('management');
    await view.click('关闭');
    expect(new URLSearchParams(view.router.state.location.search).get('scope')).toBe('management');
    expect(new URLSearchParams(view.router.state.location.search).has('version')).toBe(false);
    await view.click('我的用户指令');
    const params = new URLSearchParams(view.router.state.location.search);
    expect(params.has('view')).toBe(false);
    expect(params.get('scope')).toBe('management');
  } finally { await view.close(); }
});
