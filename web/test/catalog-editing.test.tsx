// @vitest-environment jsdom
import { act } from 'react';
import { type QueryClient } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import Catalog, { CatalogProfileEditor } from '@/features/agent-config/codex/Catalog';
import { createTestQueryClient, flush, mountRoute, type MountedApp } from './harness';

let host: HTMLDivElement;
let client: QueryClient;
let app: MountedApp | null = null;
let stored = profile();
let failRead = false;
let holdSave = false;
let saveGate = Promise.withResolvers<void>();
function profile() {
  return { id: 'example', name: 'Original', framework: 'codex', upstreamAlias: null,
    data: { entries: [{ model: 'model-a', displayName: 'Model A', contextWindow: 400000, reasoningLevels: ['high'] }] } };
}
beforeEach(() => {
  client = createTestQueryClient();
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
});
afterEach(async () => {
  saveGate.resolve();
  if (app) { await app.unmount(); app = null; }
  else client.clear();
  vi.restoreAllMocks(); vi.unstubAllGlobals();
});
async function mount() {
  app = await mountRoute(null, {
    client,
    routes: [
      { path: '/agent-config/codex/example', element: <CatalogProfileEditor id="example" /> },
      { path: '/agent-config/codex', element: <Catalog /> },
    ],
    initialEntries: ['/agent-config/codex/example'],
  });
  host = app.host;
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
  await act(async () => { await app!.router.navigate('/agent-config/codex/example'); });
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

it('auto-generates a valid slug ID when creating a Codex catalog with blank ID', async () => {
  let createdBody: Record<string, unknown> | null = null;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/catalog/profiles' && init?.method === 'POST') {
      createdBody = JSON.parse(String(init.body));
      return Response.json({ ...createdBody, framework: 'codex' }, { status: 201 });
    }
    if (path.startsWith('/v1/catalog/profiles')) return Response.json({ items: [] });
    if (path.startsWith('/v1/model-bindings')) return Response.json({ groups: [], activeAlias: null });
    throw Error(`Unexpected request: ${path}`);
  }));
  app = await mountRoute(null, {
    client,
    withToast: true,
    routes: [
      { path: '/agent-config/codex/new', element: <CatalogProfileEditor id="new" /> },
      { path: '/agent-config/codex', element: <div>Catalog list</div> },
    ],
    initialEntries: ['/agent-config/codex/new'],
  });
  host = app.host;
  await flush();
  await changeName('OpenAI Primary');
  const modelInput = host.querySelector<HTMLInputElement>('[aria-label="实际请求模型"]')!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(modelInput, 'gpt-5.3-codex');
    modelInput.dispatchEvent(new Event('input', { bubbles: true }));
  });
  const createBtn = [...host.querySelectorAll('button')].find((b) => b.textContent?.trim() === '创建配置')!;
  await act(async () => createBtn.click());
  await flush();
  expect(createdBody).not.toBeNull();
  expect(createdBody!.id).toBe('openai-primary');
  expect(createdBody!.name).toBe('OpenAI Primary');
});
