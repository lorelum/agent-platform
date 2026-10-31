// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider, type RouterProviderProps } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setTimeout as delay } from 'node:timers/promises';
import ExternalCLI from '../src/features/assembly/ExternalCLI';

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: RouterProviderProps['router'];
let saveGate = Promise.withResolvers<void>();
const config = { id: 'github-example', name: 'Example', login: 'fixture-account', accountId: 123,
  secretName: 'github-example-pat', credentialAvailable: true, workers: [] };

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  host = document.createElement('div'); document.body.append(host); root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['github-configs'], { items: [config], ghVersion: '2.97.0' });
  saveGate = Promise.withResolvers<void>();
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/github-configs' && init?.method === 'POST') {
      const { name } = JSON.parse(String(init.body));
      await saveGate.promise;
      return Response.json({ ...config, id: 'github-created', name }, { status: 201 });
    }
    if (path === '/v1/github-configs') return Response.json({ items: [config], ghVersion: '2.97.0' });
    throw Error(`Unexpected request: ${path}`);
  }));
  router = createMemoryRouter([{ path: '/', element: <ExternalCLI /> }]);
});
afterEach(async () => {
  saveGate.resolve();
  await act(async () => root.unmount()); router.dispose(); client.clear(); host.remove();
  vi.restoreAllMocks(); vi.unstubAllGlobals();
});
async function flush() { await act(async () => { await delay(15); }); }
async function click(text: string, scope: ParentNode = document) {
  const button = [...scope.querySelectorAll('button')].find(item => item.textContent?.trim() === text);
  if (!button) throw Error(`Missing button: ${text}`);
  await act(async () => button.click()); await flush();
}
function field(name: string) {
  const label = [...document.querySelectorAll('[role="dialog"] label')].find(item => item.textContent?.trim() === name);
  const input = label?.querySelector('input');
  if (!input) throw Error(`Missing input: ${name}`);
  return input;
}
async function fill(name: string, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(field(name), value);
    field(name).dispatchEvent(new Event('input', { bubbles: true }));
  });
}
async function openEditor() {
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  await click('新建 GitHub 配置');
}
it('freezes the submitted name and credential until saving completes', async () => {
  await openEditor(); await fill('名称', 'Submitted name'); await fill('PAT', 'synthetic-not-a-real-pat');
  await click('检查账号并保存');
  expect(field('名称').matches(':disabled')).toBe(true);
  expect(field('PAT').matches(':disabled')).toBe(true);
  saveGate.resolve(); await flush();
  expect(document.querySelector('[role="dialog"]')).toBeNull();
});
it.each(['new', 'rotate'])('retains a %s draft when dismissal is declined and clears it after confirmed discard', async (mode) => {
  if (mode === 'new') await openEditor();
  else {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    await click('更换 PAT');
  }
  if (mode === 'new') await fill('名称', 'Unsaved name');
  await fill('PAT', 'synthetic-not-a-real-pat');
  await act(async () => document.querySelector<HTMLButtonElement>('[role="dialog"] [aria-label="关闭"]')!.click());
  await flush();
  const confirmation = document.querySelector('.dialog-confirmation');
  expect(confirmation).not.toBeNull();
  await click('取消', confirmation!);
  expect(field('PAT').value).toBe('synthetic-not-a-real-pat');
  if (mode === 'new') expect(field('名称').value).toBe('Unsaved name');
  await act(async () => document.querySelector<HTMLButtonElement>('[role="dialog"] [aria-label="关闭"]')!.click());
  await flush(); await click('放弃更改', document.querySelector('.dialog-confirmation')!);
  expect(document.querySelector('[role="dialog"]')).toBeNull();
  await click(mode === 'new' ? '新建 GitHub 配置' : '更换 PAT');
  expect(field('PAT').value).toBe('');
  if (mode === 'new') expect(field('名称').value).toBe('');
});
it('refreshes the account and credential availability after a successful check', async () => {
  const previous = { ...config, login: 'old-login', credentialAvailable: false };
  const checked = { ...config, login: 'renamed-login', credentialAvailable: true };
  client.setQueryData(['github-configs'], { items: [previous], ghVersion: '2.97.0' });
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === `/v1/github-configs/${config.id}/check`) return Response.json(checked);
    if (path === '/v1/github-configs') return Response.json({ items: [checked], ghVersion: '2.97.0' });
    throw Error(`Unexpected request: ${path}`);
  }));
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  expect(host.querySelector('tbody')?.textContent).toContain('old-login');
  await click('检查账号');
  expect(host.querySelector('tbody')?.textContent).toContain('renamed-login');
  expect(host.querySelector('tbody')?.textContent).not.toContain('old-login');
  expect(host.querySelector('tbody')?.textContent).toContain('Secret 已保存');
});
