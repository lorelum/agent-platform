// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider, type RouterProviderProps } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setTimeout as delay } from 'node:timers/promises';
import Catalog, { CatalogProfileEditor } from '../src/features/assembly/Catalog';

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: RouterProviderProps['router'];
let stored = profile();
let failRead = false;
let holdSave = false;
let saveGate = Promise.withResolvers<void>();
function profile() {
  return { id: 'example', name: 'Original', framework: 'codex', upstreamAlias: null,
    data: { entries: [{ model: 'model-a', displayName: 'Model A', contextWindow: 400000, reasoningLevels: ['high'] }] } };
}
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  host = document.createElement('div'); document.body.append(host); root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['gateway', 'config'], { upstreamBaseURL: 'https://example.invalid', apiKey: { configured: false } });
  client.setQueryData(['gateway', 'upstreams'], { groups: [], activeAlias: null });
  stored = profile(); failRead = false; holdSave = false; saveGate = Promise.withResolvers<void>();
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/catalog/profiles/example') {
      if (init?.method === 'PUT') {
        const next = JSON.parse(String(init.body));
        if (holdSave) await saveGate.promise;
        stored = { ...stored, ...next };
        return Response.json(stored);
      }
      return failRead ? Response.json({ error: 'unavailable' }, { status: 503 }) : Response.json(stored);
    }
    if (path.startsWith('/v1/catalog/profiles')) return Response.json({ items: [stored] });
    throw Error(`Unexpected request: ${path}`);
  }));
  router = createMemoryRouter([
    { path: '/agent-config/codex/example', element: <CatalogProfileEditor id="example" /> },
    { path: '/agent-config/codex', element: <Catalog /> },
  ], { initialEntries: ['/agent-config/codex/example'] });
});
afterEach(async () => {
  saveGate.resolve();
  await act(async () => root.unmount()); router.dispose(); client.clear(); host.remove();
  vi.restoreAllMocks(); vi.unstubAllGlobals();
});
async function flush() { await act(async () => { await delay(15); }); }
async function mount() {
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  await flush();
}
function nameInput() {
  const label = [...host.querySelectorAll('label')].find(item => item.textContent?.trim() === '名称');
  const input = label?.querySelector('input');
  if (!input) throw Error('Missing name input');
  return input;
}
async function changeName(value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(nameInput(), value);
    nameInput().dispatchEvent(new Event('input', { bubbles: true }));
  });
}
async function save() {
  const button = [...host.querySelectorAll('button')].find(item => item.textContent?.trim() === '保存更改');
  if (!button) throw Error('Missing save button');
  await act(async () => button.click());
  await flush();
}
it('reopens the saved name and per-model image declaration instead of a stale cached profile', async () => {
  await mount();
  await changeName('Saved');
  const checkbox = () => [...host.querySelectorAll('label')].find(item => item.textContent?.includes('支持图片输入'))!.querySelector('input')!;
  expect(checkbox().checked).toBe(false);
  await act(async () => checkbox().click());
  await save();
  await act(async () => { await router.navigate('/agent-config/codex/example'); });
  await flush();
  expect(checkbox().checked).toBe(true);
  expect(nameInput().value).toBe('Saved');
});
it('retains the dirty draft through a failed background refresh and recovery', async () => {
  await mount(); await changeName('Unsaved'); failRead = true;
  await act(async () => { await client.refetchQueries({ queryKey: ['catalog', 'profile', 'example'] }); });
  await flush();
  expect(nameInput().value).toBe('Unsaved');
  failRead = false;
  await act(async () => { await client.refetchQueries({ queryKey: ['catalog', 'profile', 'example'] }); });
  await flush();
  expect(nameInput().value).toBe('Unsaved');
});
it('prevents edits while the submitted snapshot is being saved', async () => {
  await mount(); await changeName('Submitted'); holdSave = true; await save();
  expect(nameInput().matches(':disabled')).toBe(true);
  saveGate.resolve(); await flush();
  expect(stored.name).toBe('Submitted');
});

it('skips serialization while the JSON preview is collapsed and shows the current model when open', async () => {
  const stringify = vi.spyOn(JSON, 'stringify');
  try {
    await mount();
    const input = host.querySelector<HTMLInputElement>('[aria-label="实际请求模型"]')!;
    const summary = [...host.querySelectorAll('summary')].find((item) => item.textContent === 'data JSON')!;
    const details = summary.closest('details')!;
    const changeModel = async (value: string) => {
      await act(async () => {
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(input, value);
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
    };
    const serializationCount = () => stringify.mock.calls.filter(([value]) => Array.isArray(value?.entries)).length;
    expect(serializationCount()).toBe(0);
    await changeModel('edited-while-closed');
    expect(serializationCount()).toBe(0);
    expect(details.querySelector('pre')).toBeNull();

    await act(async () => summary.click());
    await flush();
    expect(details.querySelector('pre')?.textContent).toContain('"model": "edited-while-closed"');
    await changeModel('edited-while-open');
    expect(details.querySelector('pre')?.textContent).toContain('"model": "edited-while-open"');

    await act(async () => summary.click());
    await flush();
    const before = serializationCount();
    await changeModel('edited-after-closing');
    expect(serializationCount()).toBe(before);
  } finally {
    stringify.mockRestore();
  }
});
