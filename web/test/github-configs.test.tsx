// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider, type RouterProviderProps } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setTimeout as delay } from 'node:timers/promises';
import type { Schemas } from '../src/api/client';
import ExternalCLI from '../src/features/assembly/ExternalCLI';
import ContainerDetail from '../src/features/environments/ContainerDetail';

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: RouterProviderProps['router'];
let state: Schemas['GitHubAuthorization']['state'];
let startGate = Promise.withResolvers<void>();
let writes: string[];
let effectiveLogin: string;
const config = { id: 'github-example', name: 'Example', login: 'fixture-account', accountId: 123,
  secretName: 'github-example-oauth', credentialAvailable: true, workers: [] };
function attempt() {
  return { id: 'fixture-attempt', configId: config.id, state, expiresAt: '2026-10-31T12:15:00Z',
    ...(state === 'waiting' ? { user_code: 'ABCD-1234', verification_uri: 'https://github.com/login/device' } : {}) };
}

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  host = document.createElement('div'); document.body.append(host); root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['github-configs'], { items: [config], ghVersion: '2.97.0' });
  state = 'waiting'; writes = []; startGate = Promise.withResolvers<void>();
  effectiveLogin = config.login;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path.startsWith('/v1/github-authorizations/')) {
      if (init?.method === 'PUT') { writes.push(path); await startGate.promise; }
      if (init?.method === 'DELETE' && state === 'waiting') state = 'cancelled';
      return Response.json(attempt());
    }
    if (path === '/v1/github-configs') return Response.json({ items: [{ ...config, login: effectiveLogin }], ghVersion: '2.97.0' });
    if (path === '/v1/containers/ctr-fixture') return Response.json({
      id: 'ctr-fixture', name: 'Worker', framework: 'codex', status: 'running', agents: ['codex'], version: 0,
      github: { ...config, login: effectiveLogin },
    });
    if (path === '/v1/containers/ctr-fixture/config') return Response.json({ version: 0, config: {} });
    throw Error(`Unexpected request: ${path}`);
  }));
  router = createMemoryRouter([
    { path: '/', element: <ExternalCLI /> },
    { path: '/environments/ctr-fixture', element: <ContainerDetail id="ctr-fixture" /> },
  ]);
});
afterEach(async () => {
  startGate.resolve();
  await act(async () => root.unmount()); router.dispose(); client.clear(); host.remove();
  vi.restoreAllMocks(); vi.unstubAllGlobals();
});
async function flush() { await act(async () => { await delay(15); }); }
async function click(text: string, scope: ParentNode = document) {
  const button = [...scope.querySelectorAll('button')].find(item => item.textContent?.trim() === text);
  if (!button) throw Error(`Missing button: ${text}`);
  await act(async () => button.click()); await flush();
}
async function mount() {
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
}
async function beginReauthorization() {
  await mount(); await click('重新授权');
  startGate.resolve(); await click('网页授权');
}

it('cancels only the attempt and retains the effective configuration', async () => {
  await beginReauthorization();
  const link = document.querySelector<HTMLAnchorElement>('[role="dialog"] a');
  expect(link?.href).toBe('https://github.com/login/device');
  expect(document.querySelector('[role="dialog"] strong.mono')?.textContent).toBe('ABCD-1234');
  await click('取消', document.querySelector('[role="dialog"]')!);
  expect(state).toBe('cancelled');
  expect(document.querySelector('[role="dialog"]')).toBeNull();
  expect(host.querySelector('tbody')?.textContent).toContain(config.login);
  expect(writes).toHaveLength(1);
});

it('keeps an unconfirmed save distinct from cancellation and never resubmits it', async () => {
  await beginReauthorization();
  state = 'unconfirmed';
  await click('刷新状态');
  expect(document.querySelector('[role="dialog"] [role="status"]')?.textContent).toContain('未确认');
  expect(document.querySelector('[role="dialog"] a')).toBeNull();
  await click('刷新状态');
  expect(writes).toHaveLength(1);
  expect(host.querySelector('tbody')?.textContent).toContain(config.login);
  await click('关闭', document.querySelector('[role="dialog"]')!);
  expect(state).toBe('unconfirmed');
});

it('freezes a submitted name and does not start a second attempt during acceptance', async () => {
  client.setQueryData(['github-configs'], { items: [], ghVersion: '2.97.0' });
  await mount(); await click('新建 GitHub 配置');
  const input = document.querySelector<HTMLInputElement>('[role="dialog"] input')!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(input, 'Submitted name');
    input.dispatchEvent(new Event('input', { bubbles: true }));
  });
  await click('网页授权');
  expect(input.disabled).toBe(true);
  expect(writes).toHaveLength(1);
  startGate.resolve(); await flush();
  await click('刷新状态');
  expect(writes).toHaveLength(1);
});

it('refreshes a cached environment account after the shared configuration is reauthorized', async () => {
  client.setQueryData(['environment', 'ctr-fixture'], {
    id: 'ctr-fixture', name: 'Worker', framework: 'codex', status: 'running', agents: ['codex'], version: 0,
    github: config,
  });
  await beginReauthorization();
  effectiveLogin = 'renamed-account';
  state = 'succeeded';
  await click('刷新状态');
  await click('关闭', document.querySelector('[role="dialog"]')!);
  await act(async () => { await router.navigate('/environments/ctr-fixture'); });
  await flush();
  expect(host.textContent).toContain('renamed-account');
  expect(host.textContent).not.toContain('fixture-account');
});
