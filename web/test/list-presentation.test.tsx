// @vitest-environment jsdom
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { expect, it, vi } from 'vitest';
import Catalog from '../src/features/assembly/Catalog';
import OmpConfigs from '../src/features/assembly/OmpConfigs';

it.each([
  { Page: Catalog, key: ['catalog', 'profiles', 'codex'], action: '新建目录', noun: '模型目录',
    item: { id: 'example', name: 'Example', framework: 'codex', data: { entries: [] }, upstreamAlias: null, version: 1, updatedAt: '2026-10-27T00:00:00Z' } },
  { Page: OmpConfigs, key: ['omp', 'configs'], action: '新建配置', noun: '配置',
    item: { id: 'example', name: 'Example', version: 1, updatedAt: '2026-10-27T00:00:00Z' } },
])('shows one $action entry and a nonzero footer count', async ({ Page, key, action, noun, item }) => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(key, []);
  const router = createMemoryRouter([{ path: '/', element: <Page /> }]);
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  const actions = () => [...host.querySelectorAll('button')].filter((button) => button.textContent?.trim() === action);
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    expect(actions()).toHaveLength(1);
    expect(host.querySelector('.empty-state')?.textContent).toContain(action);
    expect(host.querySelector('.list-summary')).toBeNull();
    expect(host.querySelector('[aria-label^="刷新"]')).not.toBeNull();
    await act(async () => {
      client.setQueryData(key, [item]);
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(actions()).toHaveLength(1);
    expect(host.querySelector('.empty-state')).toBeNull();
    expect(host.querySelector('.list-summary')?.textContent).toBe(`本页 1 个${noun}`);
    expect(host.querySelector('.table-scroll')).not.toBeNull();
  } finally {
    await act(async () => root.unmount());
    router.dispose();
    client.clear();
    host.remove();
    vi.unstubAllGlobals();
  }
});
