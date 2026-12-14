// @vitest-environment jsdom
import { act, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { AssemblyFeedback } from '../src/features/assembly/AssemblyFeedback';
import { CatalogProfileEditor } from '../src/features/assembly/Catalog';
import ContainerDetail from '../src/features/environments/ContainerDetail';
import Gateway from '../src/features/gateway/Gateway';
import { gatewayKeys, PROTOCOLS } from '../src/features/gateway/gateway-helpers';

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: ReturnType<typeof createMemoryRouter>;
const slot = { upstreamBaseURL: 'https://upstream.example', generation: 1,
  apiKey: { configured: true, fingerprint: 'fixture' } };

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  host = document.createElement('div'); document.body.append(host); root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['gateway', 'config'], slot);
  client.setQueryData(['gateway', 'upstreams'], { groups: [], activeAlias: null });
  for (const protocol of PROTOCOLS) {
    client.setQueryData(gatewayKeys.config(protocol), slot);
    client.setQueryData(gatewayKeys.upstreams(protocol), { groups: [], activeAlias: null });
    client.setQueryData(['provided', 'bindings', protocol], { groups: [], activeAlias: null });
  }
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path.startsWith('/v1/provided-models')) return Response.json({ models: [{ id: 'model-a' }] });
    throw Error(`Unexpected request: ${path}`);
  }));
});
afterEach(async () => {
  await act(async () => root.unmount()); router?.dispose(); client.clear(); host.remove();
  vi.restoreAllMocks(); vi.unstubAllGlobals();
});
async function mount(page: ReactNode) {
  router = createMemoryRouter([{ path: '/', element: <AssemblyFeedback scope="owned" pageClient={client}>{page}</AssemblyFeedback> }]);
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
}
async function click(element: HTMLElement) { await act(async () => element.click()); }
function button(text: string) {
  const item = [...document.querySelectorAll<HTMLButtonElement>('button')].find(x => x.textContent?.trim() === text);
  if (!item) throw Error(`Missing button: ${text}`); return item;
}
async function input(element: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(element, value);
    element.dispatchEvent(new Event('input', { bubbles: true }));
  });
}
async function flush() { await act(async () => { await new Promise(resolve => setTimeout(resolve, 15)); }); }

it.each([false, true])('imports into only an untouched blank mapping (edited=%s)', async (edited) => {
  await mount(<CatalogProfileEditor id="new" />);
  if (edited) await input(host.querySelector<HTMLInputElement>('[aria-label="上下文窗口"]')!, '1M');
  await click([...host.querySelectorAll<HTMLElement>('summary')].find(x => x.textContent === '导入上游模型')!);
  await click(button('拉取名单')); await flush(); await click(button('model-a'));
  const models = [...host.querySelectorAll<HTMLInputElement>('[aria-label="实际请求模型"]')].map(x => x.value);
  expect(models).toEqual(edited ? ['', 'model-a'] : ['model-a']);
  if (edited) expect(host.querySelector<HTMLInputElement>('[aria-label="上下文窗口"]')!.value).toBe('1M');
});

it('commits custom reasoning tokens on Enter, deduplicates them and adjusts the default when removing tokens', async () => {
  await mount(<CatalogProfileEditor id="new" />);
  const levels = host.querySelector<HTMLInputElement>('[aria-label="思考等级"]')!;
  for (let attempt = 0; attempt < 2; attempt++) {
    await input(levels, 'provider-specific');
    await act(async () => levels.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true })));
  }
  expect([...host.querySelectorAll('.reasoning-token')].map(x => x.textContent?.trim()))
    .toEqual(['low', 'medium', 'high', 'xhigh', 'provider-specific']);
  for (const level of ['high', 'low', 'medium', 'xhigh']) {
    await click(host.querySelector<HTMLButtonElement>(`[aria-label="移除思考等级 ${level}"]`)!);
  }
  expect(host.querySelector('[aria-label="默认思考等级"]')!.textContent).toBe('provider-specific');
});

it('locks Codex application to the current environment and waits for operation-scoped evidence after acceptance', async () => {
  const detail = { id: 'example', name: 'Example', status: 'running', version: 1, agents: ['codex'] };
  const profile = { id: 'catalog-a', name: 'Catalog A', framework: 'codex', upstreamAlias: null,
    data: { entries: [{ model: 'model-a', displayName: 'Model A', contextWindow: 400000, reasoningLevels: ['high'] }] } };
  client.setQueryData(['environment', 'example'], detail);
  client.setQueryData(['environment-config', 'example'], { version: 1, config: null });
  client.setQueryData(['catalog', 'profiles', 'codex'], [profile]);
  const writes: Array<{ path: string; body: unknown }> = [];
  const reads: string[] = [];
  const { promise: operationResponse, resolve: finishOperation } = Promise.withResolvers<Response>();
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers/example/catalog-profile' && init?.method === 'POST') {
      writes.push({ path, body: JSON.parse(String(init.body)) });
      return Response.json({ containerId: 'example', profileId: 'catalog-a', operationId: 'operation-a', status: 'accepted' }, { status: 202 });
    }
    if (path === '/v1/containers/example/catalog-profile') {
      reads.push(path);
      return Response.json({
        containerId: 'example', status: 'activated', profileId: 'catalog-a',
        result: {
          catalogSHA256: 'previous-catalog',
          file: { status: 'succeeded' },
          discovery: { status: 'succeeded' },
          directories: [{ cwd: '/workspace/previous', status: 'succeeded' }],
          sessions: [{ agentId: 'previous-agent', cwd: '/workspace/previous', status: 'skipped', reason: 'next-start' }],
        },
      });
    }
    if (path === '/v1/containers/example/catalog-profile?operationId=operation-a') {
      reads.push(path);
      return operationResponse;
    }
    if (path.startsWith('/v1/provided-models')) return Response.json({ models: [{ id: 'model-a' }] });
    if (path === '/v1/containers' || path.startsWith('/v1/containers?')) return Response.json({ items: [detail], next_page_token: '' });
    if (path === '/v1/containers/example') return Response.json(detail);
    throw Error(`Unexpected request: ${path}`);
  }));
  await mount(<ContainerDetail id="example" />);
  await click(button('Agents')); await flush();
  expect(document.querySelector('[aria-label="选择目标环境"]')).toBeNull();
  expect(document.querySelector('[role="dialog"]')).toBeNull();
  await click([...host.querySelectorAll<HTMLElement>('button')].find(x => x.textContent?.includes('查看应用详情'))!);
  expect(host.querySelector('.env-apply-result')?.textContent).toContain('previous-agent');
  expect(vi.mocked(fetch).mock.calls.some(([path]) => String(path).startsWith('/v1/provided-models'))).toBe(false);
  await click(button('开始应用模型目录')); await flush();
  expect(vi.mocked(fetch).mock.calls.filter(([path]) => String(path).startsWith('/v1/provided-models'))).toHaveLength(1);
  await click(button('应用模型目录')); await flush();
  expect(writes).toEqual([{ path: '/v1/containers/example/catalog-profile', body: { profileId: 'catalog-a' } }]);
  expect(reads).toEqual([
    '/v1/containers/example/catalog-profile',
    '/v1/containers/example/catalog-profile?operationId=operation-a',
  ]);
  expect(host.querySelector('.assembly-notices [role="status"]')?.textContent).toContain('Example · Codex 模型目录：处理中');
  expect(host.querySelector('.env-apply-result')).toBeNull();
  await act(async () => finishOperation(Response.json({
    containerId: 'example', profileId: 'catalog-a', operationId: 'operation-a', status: 'unknown',
    failedReason: '本次操作证据尚未确认',
  })));
  await flush();
  const notice = host.querySelector('.assembly-notices [role="alert"]');
  expect(notice?.textContent).toContain('结果无法确认');
  expect(notice?.textContent).toContain('本次操作证据尚未确认');
  expect(notice?.querySelector('a')?.getAttribute('href')).toBe('/environments/example?tab=agents');
  expect(host.querySelector('.env-apply-result')?.textContent).not.toContain('previous-agent');
});

it('follows the associated upstream and clears old model results before loading the new source', async () => {
  const groups = { groups: [{ alias: 'upstream-a' }], activeAlias: 'default-a' };
  client.setQueryData(['provided', 'bindings', 'responses'], groups);
  await mount(<CatalogProfileEditor id="new" />);
  await click([...host.querySelectorAll<HTMLElement>('summary')].find(x => x.textContent === '导入上游模型')!);
  expect(host.querySelector('[aria-label="上游来源"]')!.textContent).toContain('default-a');
  await click(button('拉取名单')); await flush();
  expect(host.querySelector('.config-chips')!.textContent).toContain('model-a');
  await click(host.querySelector<HTMLButtonElement>('[aria-label="关联上游"]')!);
  await click([...document.querySelectorAll<HTMLElement>('[role="option"]')].find(x => x.textContent === 'upstream-a')!);
  expect(host.querySelector('[aria-label="上游来源"]')!.textContent).toBe('upstream-a');
  expect(host.querySelector('.config-chips')).toBeNull();
  await click(button('拉取名单')); await flush();
  const discoveryRequests = vi.mocked(fetch).mock.calls.filter(([path]) => String(path).startsWith('/v1/provided-models'));
  expect(new URL(String(discoveryRequests.at(-1)![0]), 'https://console.test').searchParams.get('alias')).toBe('upstream-a');
});

it('shows per-protocol discovery results without calling retired diagnostics or an unconfigured slot', async () => {
  client.setQueryData(gatewayKeys.config('chat'), { ...slot, upstreamBaseURL: '', apiKey: { configured: false } });
  const fetchMock = vi.fn(async (path: string) => path.includes('protocol=messages')
    ? Response.json({ error: { code: 'UPSTREAM_UNREACHABLE', message: 'unreachable' } }, {status: 502})
    : Response.json({ models: [{id: 'one'}] }));
  vi.stubGlobal('fetch', fetchMock);
  await mount(<Gateway />); await flush();
  const row = (protocol: string) => [...host.querySelectorAll('tbody tr')].find(x => x.textContent?.startsWith(protocol))!;
  expect(row('Responses').textContent).toContain('待探测');
  expect(fetchMock.mock.calls.filter(([path]) => path.startsWith('/v1/catalog/upstream-models'))).toEqual([]);
  const probe = (protocol: string) => [...row(protocol).querySelectorAll<HTMLButtonElement>('button')].find(x => x.textContent === '探测')!;
  await click(probe('Responses')); await flush();
  await click(probe('Messages')); await flush();
  expect(row('Responses').textContent).toContain('目录可达');
  expect(row('Messages').textContent).toContain('失败');
  expect(row('Chat Completions').textContent).toContain('未配置');
  expect(fetchMock.mock.calls.map(x => x[0]).sort()).toEqual([
    '/v1/catalog/upstream-models?protocol=messages', '/v1/catalog/upstream-models?protocol=responses',
  ]);
  fetchMock.mockImplementation(async () => Response.json({error: {code: 'UPSTREAM_UNREACHABLE', message: 'unreachable'}}, {status: 502}));
  await act(async () => client.setQueryData(gatewayKeys.config('responses'), {...slot, generation: 2})); await flush(); await flush();
  expect(row('Responses').textContent).toContain('待探测');
  expect(fetchMock.mock.calls.filter(([path]) => path.startsWith('/v1/catalog/upstream-models'))).toHaveLength(2);
  await click(probe('Responses')); await flush();
  expect(row('Responses').textContent).toContain('失败');
});
