// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act, type ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { expect, it, vi } from 'vitest';
import type * as UI from '../src/shared/ui';
import PublicLibrary from '../src/features/assembly/PublicLibrary';
import type { PublicVersionSummary } from '../src/features/assembly/public-resources-api';

vi.mock('../src/shared/ui', async (original) => ({
  ...await original<typeof UI>(),
  Dialog: ({ title, children }: { title: string; children: ReactNode }) => <section role="dialog" aria-label={title}>{children}</section>,
}));

async function mountLibrary() {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const current: PublicVersionSummary = {
    id: 'public-v1', resourceId: 'resource', kind: 'instruction', name: 'Shared fixture',
    authorId: 'author', author: 'Author', version: 1, sourceId: 'private-source',
    sourceRevision: 1, publishedAt: '2026-11-17T00:00:00Z', withdrawn: false,
  };
  const candidate: PublicVersionSummary = { ...current, id: 'public-v2', version: 2, sourceRevision: 2 };
  const requests: Array<{ path: string; method: string }> = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    requests.push({ path, method: init?.method ?? 'GET' });
    if (path === '/v1/public-resources?kind=instruction') return Response.json({ items: [current] });
    if (path === '/v1/public-resources?kind=plugin') return Response.json({ items: [] });
    if (path === '/v1/public-resources/public-v1/updates') return Response.json({ items: [candidate] });
    const version = path === '/v1/public-resources/public-v1' ? current : path === '/v1/public-resources/public-v2' ? candidate : null;
    if (version) return Response.json({ ...version, instruction: { id: version.id, name: version.name, agent: 'codex', revision: version.version, content: version.version === 1 ? 'Original instructions' : 'Changed candidate instructions' } });
    throw new Error(`Unexpected request: ${path}`);
  }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['session'], { id: 'admin', admin: true });
  const router = createMemoryRouter([{ path: '/public-resources', element: <PublicLibrary /> }], {
    initialEntries: ['/public-resources?kind=instruction&scope=management'],
  });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  await act(async () => { await delay(10); });
  const click = async (name: string) => {
    const button = [...host.querySelectorAll<HTMLButtonElement>('button')].find((item) => item.textContent?.trim() === name);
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

it('loads exact candidate content from metadata-only updates without writing', async () => {
  const view = await mountLibrary();
  try {
    await view.click('Shared fixture');
    await view.click('检查新版本');
    expect(view.host.textContent).toContain('Original instructions');
    expect(view.requests.some((request) => request.path === '/v1/public-resources/public-v2')).toBe(false);
    const comparison = view.host.querySelector('details');
    if (!comparison) throw new Error('Missing candidate comparison');
    await act(async () => { comparison.open = true; comparison.dispatchEvent(new Event('toggle')); await delay(10); });
    expect(view.host.textContent).toContain('Changed candidate instructions');
    expect(view.requests.some((request) => request.path === '/v1/public-resources/public-v2')).toBe(true);
    expect(view.requests.every((request) => request.method === 'GET')).toBe(true);
  } finally { await view.close(); }
});

it('retains management authority while opening, closing, and switching resource types', async () => {
  const view = await mountLibrary();
  try {
    await view.click('Shared fixture');
    expect(new URLSearchParams(view.router.state.location.search).get('scope')).toBe('management');
    expect([...view.host.querySelectorAll('button')].some((button) => button.textContent?.trim() === '下架')).toBe(true);
    await view.click('关闭');
    expect(new URLSearchParams(view.router.state.location.search).get('scope')).toBe('management');
    expect(new URLSearchParams(view.router.state.location.search).has('version')).toBe(false);
    await view.click('Plugin');
    const params = new URLSearchParams(view.router.state.location.search);
    expect(params.get('kind')).toBe('plugin');
    expect(params.get('scope')).toBe('management');
  } finally { await view.close(); }
});
