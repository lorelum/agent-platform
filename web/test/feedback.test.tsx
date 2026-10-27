// @vitest-environment jsdom
import { act, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { readFileSync } from 'node:fs';
import { SelectMenu } from '../src/ui';
import YamlEditor from '../src/YamlEditor';
import { CatalogProfileEditor } from '../src/pages/Catalog';
import ContainerDetail from '../src/pages/ContainerDetail';
import RuntimeAssets from '../src/pages/RuntimeAssets';
import Gateway from '../src/pages/Gateway';
import { GatewayUpstreamsTab } from '../src/pages/GatewayUpstreamGroups';
import { gatewayKeys, PROTOCOLS } from '../src/pages/gateway-helpers';

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: ReturnType<typeof createMemoryRouter>;
let style: HTMLStyleElement;
const slot = { upstreamBaseURL: 'https://upstream.example', generation: 1,
  apiKey: { configured: true, fingerprint: 'fixture' } };

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  host = document.createElement('div'); document.body.append(host); root = createRoot(host);
  style = document.createElement('style');
  style.textContent = readFileSync('src/styles.css', 'utf8');
  document.head.append(style);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['gateway', 'config'], slot);
  client.setQueryData(['gateway', 'upstreams'], { groups: [], activeAlias: null });
  for (const protocol of PROTOCOLS) {
    client.setQueryData(gatewayKeys.config(protocol), slot);
    client.setQueryData(gatewayKeys.upstreams(protocol), { groups: [], activeAlias: null });
  }
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path.startsWith('/v1/catalog/upstream-models')) return Response.json({ models: [{ id: 'model-a' }] });
    throw Error(`Unexpected request: ${path}`);
  }));
});
afterEach(async () => {
  await act(async () => root.unmount()); router?.dispose(); client.clear(); host.remove(); style.remove();
  vi.restoreAllMocks(); vi.unstubAllGlobals();
});
async function mount(page: ReactNode) {
  router = createMemoryRouter([{ path: '/', element: page }]);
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

it('keeps the combobox live region mounted without an empty padded row', async () => {
  await mount(<SelectMenu ariaLabel="配置" searchable value="a" options={[{value: 'a', label: 'Config A'}]} onChange={() => {}} />);
  await click(host.querySelector<HTMLButtonElement>('[aria-label="配置"]')!);
  const empty = document.querySelector<HTMLElement>('.picker-empty')!;
  expect(empty.getAttribute('role')).toBe('status');
  expect(empty.textContent).toBe('');
  expect(parseFloat(getComputedStyle(empty).paddingTop)).toBe(0);
  await input(document.querySelector<HTMLInputElement>('.picker-search')!, 'missing');
  expect(empty.textContent).toBe('无匹配项');
  expect(getComputedStyle(empty).paddingTop).toBe('16px');
});

it('uses a bounded content-height editor for short forms without shrinking OMP file editors', async () => {
  await mount(<><YamlEditor compact ariaLabel="短配置" value="a: 1" onChange={() => {}} /><YamlEditor ariaLabel="文件" value="a: 1" onChange={() => {}} /></>);
  const editors = host.querySelectorAll<HTMLElement>('.cm-editor');
  expect(getComputedStyle(editors[0]).minHeight).toBe('100px');
  expect(getComputedStyle(editors[0]).maxHeight).toBe('300px');
  expect(getComputedStyle(editors[1]).minHeight).toBe('360px');
});

it.each([false, true])('imports into only an untouched blank mapping (edited=%s)', async (edited) => {
  await mount(<CatalogProfileEditor id="new" />);
  if (edited) await input(host.querySelector<HTMLInputElement>('[aria-label="上下文窗口"]')!, '1M');
  await click([...host.querySelectorAll<HTMLElement>('summary')].find(x => x.textContent === '导入上游模型')!);
  await click(button('拉取名单')); await flush(); await click(button('model-a'));
  const rows = host.querySelectorAll('.config-model-table tbody tr');
  expect(rows).toHaveLength(edited ? 2 : 1);
  const models = [...host.querySelectorAll<HTMLInputElement>('[aria-label="实际请求模型"]')].map(x => x.value);
  expect(models).toEqual(edited ? ['', 'model-a'] : ['model-a']);
  if (edited) expect(host.querySelector<HTMLInputElement>('[aria-label="上下文窗口"]')!.value).toBe('1M');
});

it('selects multiple reasoning levels and keeps the default within the selection', async () => {
  await mount(<CatalogProfileEditor id="new" />);
  const trigger = host.querySelector<HTMLButtonElement>('[aria-label="思考等级"]')!;
  expect(trigger).not.toBeNull(); await click(trigger);
  const option = (level: string) => [...document.querySelectorAll<HTMLElement>('[role="option"]')].find(x => x.textContent === level)!;
  await click(option('max')); await click(option('high'));
  expect(trigger.textContent).toContain('max');
  expect([...trigger.querySelectorAll('.selection-chip')].map(x => x.textContent)).not.toContain('high');
  expect(host.querySelector('[aria-label="默认思考等级"]')!.textContent).toBe('low');
});

it('shows per-protocol discovery results without calling retired diagnostics or an unconfigured slot', async () => {
  client.setQueryData(gatewayKeys.config('chat'), { ...slot, upstreamBaseURL: '', apiKey: { configured: false } });
  const fetchMock = vi.fn(async (path: string) => path.includes('protocol=messages')
    ? Response.json({ error: { code: 'UPSTREAM_UNREACHABLE', message: 'unreachable' } }, {status: 502})
    : Response.json({ models: [{id: 'one'}] }));
  vi.stubGlobal('fetch', fetchMock);
  await mount(<Gateway />); await flush();
  const row = (protocol: string) => [...host.querySelectorAll('tbody tr')].find(x => x.textContent?.startsWith(protocol))!;
  expect(row('Responses').textContent).toContain('正常');
  expect(row('Messages').textContent).toContain('失败');
  expect(row('Chat Completions').textContent).toContain('未配置');
  expect([...host.querySelectorAll('[role="tab"]')].map(x => x.textContent)).toEqual(['协议路由', '上游组']);
  expect(fetchMock.mock.calls.map(x => x[0]).sort()).toEqual([
    '/v1/catalog/upstream-models?protocol=messages', '/v1/catalog/upstream-models?protocol=responses',
  ]);
  fetchMock.mockImplementation(async () => Response.json({error: {code: 'UPSTREAM_UNREACHABLE', message: 'unreachable'}}, {status: 502}));
  await act(async () => client.setQueryData(gatewayKeys.config('responses'), {...slot, generation: 2})); await flush(); await flush();
  expect(row('Responses').textContent).toContain('失败');
});

it('separates historical registrations from Pi execution without deleting records', async () => {
  client.setQueryData(['resident-candidate'], null);
  client.setQueryData(['framework-images'], {items: [
    {framework: 'codex', repository: 'ghcr.io/example/old-worker', tag: 'baseline-v2.28'},
    {framework: 'pi', repository: 'ghcr.io/example/pi', tag: 'baseline-v2.22'},
  ]});
  await mount(<RuntimeAssets />);
  const rows = host.querySelectorAll('.settings-section:nth-of-type(2) table tbody tr');
  expect(rows).toHaveLength(1); expect(rows[0].textContent).toContain('pi');
  const legacy = host.querySelector<HTMLDetailsElement>('.legacy-images')!;
  expect(legacy.open).toBe(false); expect(legacy.textContent).toContain('codex');
  expect(fetch).not.toHaveBeenCalled();
  await click(button('登记镜像'));
  const framework = document.querySelector<HTMLInputElement>('input[pattern="[a-z][a-z0-9-]{0,62}"]')!;
  expect(framework.value).toBe('pi'); expect(framework.disabled).toBe(true);
});

it('uses a narrow single-column preset dialog', async () => {
  await mount(<GatewayUpstreamsTab />); await click(button('新建预置组'));
  const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
  expect(dialog.classList.contains('dialog-wide')).toBe(false);
  expect(dialog.querySelector('.form-grid')).toBeNull();
  expect(dialog.querySelectorAll('input')).toHaveLength(3);
});

it('shows each agent once and keeps generic JSON in the advanced area', async () => {
  client.setQueryData(['environment', 'example'], {id: 'example', name: 'Example', framework: 'codex', agents: ['codex','omp'], status: 'running', version: 0});
  client.setQueryData(['environment-config', 'example'], {version: 0, config: {}});
  await mount(<ContainerDetail id="example" />);
  expect(host.querySelector('.env-identity-meta')!.textContent?.match(/codex/g)).toHaveLength(1);
  expect(host.querySelector('.env-identity-meta')!.textContent).not.toContain('v0');
  const advanced = host.querySelector<HTMLDetailsElement>('.env-advanced-config')!;
  expect(advanced.open).toBe(false); expect(advanced.textContent).toContain('不修改 Agent 原生配置');
});
