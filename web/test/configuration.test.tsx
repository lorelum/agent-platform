// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createPortal } from 'react-dom';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import ContainerDetail from '../src/features/environments/ContainerDetail';
import { RuntimeUpdatePanel } from '../src/features/environments/RuntimeUpdatePanel';
import Gateway from '../src/features/gateway/Gateway';
import OmpConfigEditor from '../src/features/assembly/OmpConfigEditor';
import MCP from '../src/features/assembly/MCP';
import { PluginPanel } from '../src/features/assembly/PluginPanel';
import Plugins from '../src/features/assembly/Plugins';
import YamlEditor from '../src/shared/YamlEditor';
import { EditorView } from '@codemirror/view';
import { undo } from '@codemirror/commands';
import { gatewayKeys, PROTOCOLS } from '../src/features/gateway/gateway-helpers';

// Only replace visual primitives; forms, routing, queries and HTTP parsing stay real.
vi.mock('../src/shared/ui', async (importOriginal) => ({
  ...await importOriginal<typeof import('../src/shared/ui')>(),
  YamlEditor: ({ value, onChange, ariaLabel, readOnly }: { value: string; onChange: (value: string) => void; ariaLabel: string; readOnly?: boolean }) =>
    <textarea aria-label={ariaLabel} readOnly={readOnly} value={value} onChange={(event) => onChange(event.target.value)} />,
  Dialog: ({ title, children }: { title: string; children: ReactNode }) =>
    createPortal(<section role="dialog" aria-label={title}>{children}</section>, document.body),
}));

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: ReturnType<typeof createMemoryRouter> | undefined;
let stored = { version: 1, config: { a: 1, b: 1 } };
let writes: Array<{ version: number; config: { a: number; b: number } }>;
let gatewayWrites: Array<Record<string, string>>;
let configReadFails = false;
const slot = { upstreamBaseURL: 'https://a.example', generation: 1, apiKey: { configured: true, fingerprint: 'fixture' } };
let activeSlot = slot;

beforeEach(() => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  router = undefined;
  host = document.createElement('div');
  document.body.append(host);
  root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } });
  stored = { version: 1, config: { a: 1, b: 1 } };
  writes = [];
  gatewayWrites = [];
  configReadFails = false;
  activeSlot = slot;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers/example/config') {
      if (init?.method === 'PUT') {
        const request = JSON.parse(String(init.body));
        writes.push(request);
        if (request.version !== stored.version) {
          return Response.json({ error: { code: 'CONFLICT', message: 'version conflict' } }, { status: 409 });
        }
        stored = { version: stored.version + 1, config: request.config };
      }
      if (configReadFails) return Response.json({ error: { code: 'INTERNAL', message: 'configuration unavailable' } }, { status: 503 });
      return Response.json(stored);
    }
    if (path === '/v1/containers/example' && init?.method === 'POST') {
      return Response.json({ error: { code: 'INVALID_STATE', message: 'restart requires running status' } }, { status: 409 });
    }
    if (path === '/v1/gateway/protocols/responses/config' && init?.method === 'PUT') {
      const request = JSON.parse(String(init.body));
      gatewayWrites.push(request);
      activeSlot = { ...activeSlot, upstreamBaseURL: request.upstreamBaseURL ?? activeSlot.upstreamBaseURL, generation: activeSlot.generation + 1 };
      return Response.json(activeSlot);
    }
    const route = /^\/v1\/gateway\/protocols\/(responses|chat|messages)\/(config|upstreams)$/.exec(path);
    if ((!init?.method || init.method === 'GET') && (route || path === '/v1/gateway/upstreams')) {
      return Response.json(route?.[2] === 'config'
        ? (route[1] === 'responses' ? activeSlot : slot)
        : { groups: [], activeAlias: null });
    }
    throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
  }));
  client.setQueryData(['environment-config', 'example'], stored);
  client.setQueryData(['environment', 'example'], { id: 'example', name: 'Example', framework: 'codex', status: 'running', version: 1 });
  client.setQueryData(gatewayKeys.groups, { groups: [], activeAlias: null });
  for (const protocol of PROTOCOLS) {
    client.setQueryData(gatewayKeys.config(protocol), slot);
    client.setQueryData(gatewayKeys.upstreams(protocol), { groups: [], activeAlias: null });
  }
});

afterEach(async () => {
  await act(async () => root.unmount());
  router?.dispose();
  client.clear();
  host.remove();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

async function mount(page: ReactNode) {
  const activeRouter = createMemoryRouter([{ path: '/', element: page }]);
  router = activeRouter;
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={activeRouter} /></QueryClientProvider>));
}

function button(label: string, scope: ParentNode = document) {
  const result = [...scope.querySelectorAll('button')].find((item) => item.textContent?.trim() === label);
  if (!result) throw new Error(`Button not found: ${label}`);
  return result;
}

async function click(label: string, scope: ParentNode = document) {
  await act(async () => {
    button(label, scope).click();
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
}

async function input(element: HTMLInputElement | HTMLTextAreaElement, value: string) {
  await act(async () => {
    const prototype = element instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    Object.getOwnPropertyDescriptor(prototype, 'value')!.set!.call(element, value);
    element.dispatchEvent(new Event('input', { bubbles: true }));
  });
}

it.each(['codex', 'omp'] as const)('uninstalls only the selected %s copy of a plugin present on both Agents', async agent => {
  const inventory = { plugins: [{ id: 'shared-id', name: '同名插件', enabled: true }], hooks: [], sources: [] };
  for (const a of ['codex', 'omp']) {
    client.setQueryData(['native-plugins', 'example', a], inventory);
    client.setQueryData(['plugin-sources', a], { items: [] });
  }
  const calls: Array<[string, unknown]> = [];
  vi.stubGlobal('fetch', async (path: string, init?: RequestInit) => {
    calls.push([path, init?.body ? JSON.parse(String(init.body)) : null]);
    return Response.json(init?.method === 'POST' ? { status: 'completed', native: 'succeeded', persistence: 'succeeded' } : { ...inventory, plugins: [] });
  });
  await mount(<PluginPanel id="example" running agents={['codex', 'omp']} />);
  const row = [...host.querySelectorAll<HTMLTableRowElement>('tbody tr')].find(r => r.cells[1]?.textContent === (agent === 'codex' ? 'Codex' : 'OMP'))!;
  await click('管理', row);
  const dialog = document.querySelector('[role="dialog"]')!;
  expect(dialog.querySelector('[role="switch"], [role="combobox"]')).toBeNull();
  await click('卸载', dialog);
  expect(calls).toEqual([]);
  await click('确认卸载', dialog);
  const path = `/v1/containers/example/plugins/${agent}`;
  expect(calls).toEqual([[path, { action: 'uninstall', target: 'shared-id', confirmed: true }], [path, null]]);
  await vi.waitFor(() => expect(dialog.textContent).toContain('未安装'));
});

it.each([200, 503])('reads back only the changed Hook Agent after HTTP %i and still refreshes both manually', async status => {
  const hook = { pluginId: 'fixture', key: 'hook-1', eventName: 'SessionStart', trustStatus: 'trusted', currentHash: 'fixture-hash', enabled: true };
  const codex = '/v1/containers/example/plugins/codex';
  const omp = '/v1/containers/example/plugins/omp';
  const inventory = { plugins: [{ id: 'fixture', name: 'Fixture', enabled: true }], hooks: [hook], sources: [] };
  client.setQueryData(['native-plugins', 'example', 'codex'], inventory);
  client.setQueryData(['native-plugins', 'example', 'omp'], { ...inventory, hooks: [] });
  let enabled = true;
  const fetcher = vi.fn(async (url: string, init?: RequestInit) => {
    if (url === codex && init?.method === 'POST') {
      const request = JSON.parse(String(init.body));
      expect(request).toEqual({ action: 'disable', key: hook.key, currentHash: hook.currentHash, confirmed: true });
      enabled = status !== 200;
      return Response.json(status === 200 ? { status: 'completed', native: 'succeeded', persistence: 'succeeded' } : { error: { code: 'INTERNAL', message: 'fixture failure' } }, { status });
    }
    if (url === codex) return Response.json({ ...inventory, hooks: [{ ...hook, enabled }] });
    if (url === omp) return Response.json({ ...inventory, hooks: [] });
    throw new Error(`Unexpected request: ${url}`);
  });
  vi.stubGlobal('fetch', fetcher);

  await mount(<PluginPanel id="example" running agents={['codex', 'omp']} />);
  const refresh = host.querySelector<HTMLButtonElement>('[aria-label="刷新 Plugin 和 Hook"]')!;
  await click('查看', host);
  const toggle = document.querySelector<HTMLElement>('[role="switch"][aria-label="启用"]')!;
  await act(async () => toggle.click());
  await vi.waitFor(async () => {
    await act(async () => { await delay(0); });
    expect(toggle.getAttribute('aria-disabled')).not.toBe('true');
    expect(toggle.getAttribute('aria-checked')).toBe(String(enabled));
  });
  expect(fetcher.mock.calls.map(([url, init]) => [url, init?.method ?? 'GET'])).toEqual([[codex, 'POST'], [codex, 'GET']]);

  fetcher.mockClear();
  await act(async () => refresh.click());
  await act(async () => { await delay(0); });
  expect(fetcher.mock.calls.map(([url]) => url).sort()).toEqual([codex, omp]);
});

it.each([['MCP', MCP], ['Plugin', Plugins]])('shows all paginated environments in the top-level %s picker', async (label, Page) => {
  const workers = Array.from({ length: 102 }, (_, i) => ({ id: `worker-${i}`, name: `环境 ${i}`, status: 'released' }));
  const pages: string[] = [];
  vi.stubGlobal('fetch', async (path: string) => {
    if (path === '/v1/mcp-sources' || path.startsWith('/v1/plugin-sources?')) return Response.json({ items: [] });
    if (path.startsWith('/v1/containers?')) {
      pages.push(path);
      if (pages.length === 1) return Response.json({ items: workers.slice(0, 100), next_page_token: '+next/100=' });
      if (pages.length === 2) return Response.json({ items: workers.slice(100) });
    }
    throw new Error(`Unexpected request: ${path}`);
  });
  await mount(<Page />);
  await vi.waitFor(async () => {
    await act(async () => { await delay(0); });
    expect(pages).toEqual(['/v1/containers?page_size=100', '/v1/containers?page_token=%2Bnext%2F100%3D&page_size=100']);
  });
  const picker = host.querySelector<HTMLButtonElement>(`[aria-label="${label} 环境"]`)!;
  await act(async () => picker.click());
  expect([...document.querySelectorAll('[role="option"]')].map((item) => item.textContent?.trim())).toEqual(['资源库', ...workers.map(({ name }) => name)]);
});

function editor() {
  const field = host.querySelector('textarea');
  if (!field) throw new Error('Configuration editor not found');
  return field;
}

async function refreshSlot() {
  activeSlot = { ...slot, upstreamBaseURL: 'https://b.example', generation: 2 };
  await act(async () => {
    client.setQueryData(gatewayKeys.config('responses'), activeSlot);
  });
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
}

it('applies a private MCP with reload once and does not offer resend after an unknown result', async () => {
  const source = { id: 'mcp-private', name: 'Private fixture', revision: 2, enabled: false, transport: 'http', url: 'https://fixture.example' };
  client.setQueryData(['mcp-sources'], { items: [source] });
  client.setQueryData(['session'], { id: 'operator', admin: false });
  client.setQueryData(['containers', 'injection-targets'], [{ id: 'example', name: 'Example', status: 'running', agents: ['omp'] }]);
  const baseFetch = fetch;
  const path = '/v1/containers/example/mcp';
  const posts: Array<{ path: string; body: unknown }> = [];
  vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
    if (url === `/v1/public-copies/mcp/${source.id}`) return Response.json({});
    if (init?.method === 'POST' && (url === `${path}/preview` || url === path)) {
      posts.push({ path: url, body: JSON.parse(String(init.body)) });
      if (url === `${path}/preview`) return Response.json({ confirmation: 'private-token' });
      return Response.json({ error: { code: 'INTERNAL', message: '提交超时' } }, { status: 503 });
    }
    return baseFetch(url, init);
  });

  await mount(<MCP />);
  await click('应用', host);
  const dialog = document.querySelector('[role="dialog"]')!;
  await act(async () => dialog.querySelector<HTMLButtonElement>('[aria-label="MCP 应用目标环境"]')!.click());
  const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((item) => item.textContent?.trim() === 'Example');
  expect(option).toBeDefined();
  await act(async () => option!.click());
  expect(dialog.textContent).toContain('不会启用此 MCP');
  expect(posts).toEqual([]);
  await click('确认应用', dialog);
  const request = { agents: ['omp'], sourceIds: [], upsertSourceId: source.id, reload: true };
  expect(posts).toEqual([
    { path: `${path}/preview`, body: request },
    { path, body: { ...request, confirmation: 'private-token' } },
  ]);
  expect(dialog.textContent).toContain('提交结果未确认');
  expect([...dialog.querySelectorAll('button')].some((item) => item.textContent?.includes('确认应用'))).toBe(false);
});

describe('environment Desktop login', () => {
  it.each([
    ['https://worker.example:8443', 'worker.example:8443', '开启 SSL'],
    ['http://worker.example', 'worker.example:80', '关闭 SSL'],
  ])('copies the authority for %s and reads the password only on open', async (paseoUrl, authority, sslChoice) => {
    const password = '<assigned-password>';
    const writeText = vi.fn(async (_value: string) => {});
    vi.stubGlobal('navigator', new Proxy(navigator, {
      get: (target, key) => key === 'clipboard' ? { writeText } : Reflect.get(target, key, target),
    }));
    client.setQueryData(['environment', 'example'], {
      id: 'example', name: 'Example', framework: 'codex', status: 'running', version: 1, paseoUrl,
    });
    const baseFetch = fetch;
    const connectionRequests: RequestInit[] = [];
    vi.stubGlobal('fetch', async (path: RequestInfo | URL, init?: RequestInit) => {
      if (path === '/v1/containers/example/connection') {
        connectionRequests.push(init ?? {});
        return Response.json({ url: paseoUrl, password });
      }
      return baseFetch(path, init);
    });

    await mount(<ContainerDetail id="example" />);
    expect(host.textContent).toContain(`Paseo Desktop：${sslChoice}`);
    await act(async () => host.querySelector<HTMLButtonElement>('[aria-label="复制原生连接地址"]')!.click());
    expect(connectionRequests).toEqual([]);

    await click('连接信息', host);
    const dialog = document.querySelector('[role="dialog"]')!;
    expect(dialog.textContent).toContain(`Paseo Desktop：${sslChoice}`);
    expect(dialog.querySelector<HTMLInputElement>('input[type="password"]')?.value).toBe(password);
    expect(connectionRequests).toEqual([expect.objectContaining({ credentials: 'same-origin', cache: 'no-store' })]);
    await act(async () => dialog.querySelector<HTMLButtonElement>('[aria-label="复制连接地址"]')!.click());
    expect(writeText.mock.calls).toEqual([[authority], [authority]]);

    await click('关闭', dialog);
    expect(document.querySelector('#connection-password')).toBeNull();
    await click('连接信息', host);
    expect(connectionRequests).toHaveLength(2);
  });

  it('wakes a released environment and shows Bridge pending only after a runtime observation reports it', async () => {
    let status = 'released';
    let observed: { state: string; reason?: string } = { state: 'released', reason: 'scale_down_not_observed' };
    const detail = () => ({ id: 'example', name: 'Example', framework: 'codex', status, version: 1 });
    client.setQueryData(['environment', 'example'], detail());
    const baseFetch = fetch;
    vi.stubGlobal('fetch', async (path: RequestInfo | URL, init?: RequestInit) => {
      if (path === '/v1/containers/example') return Response.json(detail());
      if (path === '/v1/containers/example/wake' && init?.method === 'POST') {
        status = 'creating';
        observed = { state: 'updating' };
        return Response.json({ containerId: 'example', status }, { status: 202 });
      }
      if (path === '/v1/containers/example/runtime-update-status') {
        return Response.json({
          revision: 1, ...observed, pods: [], readyPods: 0, desiredReplicas: 0,
          templateMatches: false, runtimeMatches: false,
        });
      }
      return baseFetch(path, init);
    });
    const waitForText = (scope: Element, text: string) => vi.waitFor(async () => {
      await act(async () => { await delay(0); });
      expect(scope.textContent).toContain(text);
    });
    const pending = '等待 Bridge 确认目标 Pod';

    await mount(<ContainerDetail id="example" />);
    const title = host.querySelector('.env-title-row')!;
    const runtime = host.querySelector('[aria-label="运行版本"]')!;
    expect(title.textContent).toContain('已释放');
    await waitForText(runtime, '副本尚未归零');
    expect(runtime.textContent).not.toContain(pending);

    await click('唤醒', host.querySelector('.env-identity-actions')!);
    await waitForText(title, '准备中');
    await waitForText(runtime, '更新中');
    expect(runtime.textContent).not.toContain('副本尚未归零');
    expect(runtime.textContent).not.toContain(pending);

    observed = { state: 'updating', reason: 'bridge_target_pending' };
    await click('刷新运行结果', runtime);
    await waitForText(runtime, pending);

    observed = { state: 'complete' };
    await click('刷新运行结果', runtime);
    await waitForText(runtime, 'Pod / IPC 已确认');
    expect(runtime.textContent).not.toContain(pending);
  });
});

it('polls a creating worker from pending evidence through an observation error to confirmed runtime', async () => {
  const observation = {
    revision: 0, pods: [], readyPods: 0, desiredReplicas: 0,
    templateMatches: false, runtimeMatches: false,
  };
  const readStatus = vi.fn(async () => Response.json({ ...observation, state: 'accepted' }))
    .mockImplementationOnce(async () => Response.json({ ...observation, state: 'accepted' }))
    .mockImplementationOnce(async () => Response.json({
      error: { code: 'RUNTIME_OBSERVATION_UNAVAILABLE', message: '无法核验实际运行资源' },
    }, { status: 503 }))
    .mockImplementationOnce(async () => Response.json({
      ...observation, state: 'complete', desiredReplicas: 1, readyPods: 1, templateMatches: true, runtimeMatches: true,
      pods: [{ uid: 'new-pod', name: 'worker', images: { codex: 'base:baseline-v2.58' }, ready: true, target: true, initialized: true, terminating: false }],
    }));
  const baseFetch = fetch;
  vi.stubGlobal('fetch', (path: RequestInfo | URL, init?: RequestInit) =>
    path === '/v1/containers/example/runtime-update-status' ? readStatus() : baseFetch(path, init));

  await mount(<RuntimeUpdatePanel detail={{
    id: 'example', status: 'creating', version: 0,
    resident: { complete: false, combination: { base: { repository: 'base', tag: 'baseline-v2.58' }, agents: { codex: { repository: 'codex', tag: 'baseline-v2.58' } } } },
  }} />);
  const runtime = host.querySelector('[aria-label="运行版本"]')!;
  const waitForText = (text: string) => vi.waitFor(async () => {
    await act(async () => { await delay(0); });
    expect(runtime.textContent).toContain(text);
  }, { timeout: 4500 });

  await waitForText('等待运行资源就绪');
  expect(runtime.querySelector('[role="alert"]')).toBeNull();
  expect(runtime.textContent).toContain('base:baseline-v2.58');
  await waitForText('无法核验实际运行资源');
  expect(runtime.querySelector('[role="alert"]')).not.toBeNull();
  await waitForText('Pod / IPC 已确认');
  expect(runtime.querySelector('[role="alert"]')).toBeNull();
  expect(readStatus).toHaveBeenCalledTimes(3);
}, 12000);

describe('configuration draft safety', () => {
  it('keeps the draft revision through refetch and preserves the draft on 409', async () => {
    await mount(<ContainerDetail id="example" />);
    await act(async () => host.querySelector<HTMLElement>('.env-advanced-config summary')!.click());
    const field = editor();
    await input(field, '{"a":2,"b":1}');
    stored = { version: 2, config: { a: 1, b: 2 } };
    await click('刷新', field.closest('section')!);
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(client.getQueryData(['environment-config', 'example'])).toMatchObject({ version: 2 });
    await click('保存附加配置');
    expect(writes).toEqual([{ version: 1, config: { a: 2, b: 1 } }]);
    expect(stored).toEqual({ version: 2, config: { a: 1, b: 2 } });
    expect(field.value).toBe('{"a":2,"b":1}');
    configReadFails = true;
    await click('放弃草稿并加载最新配置');
    expect(field.value).toBe('{"a":2,"b":1}');
    expect(button('保存附加配置').disabled).toBe(false);
    configReadFails = false;
    await click('放弃草稿并加载最新配置');
    expect(JSON.parse(field.value)).toEqual({ a: 1, b: 2 });
    expect(button('保存附加配置').disabled).toBe(true);
    await input(field, '{"a":2,"b":2}');
    await click('保存附加配置');
    expect(writes.map(request => request.version)).toEqual([1, 2]);
    expect(stored).toEqual({ version: 3, config: { a: 2, b: 2 } });
  });

  it('advances the draft baseline after a successful save', async () => {
    await mount(<ContainerDetail id="example" />);
    await act(async () => host.querySelector<HTMLElement>('.env-advanced-config summary')!.click());
    await input(editor(), '{"a":2,"b":1}');
    await click('保存附加配置');
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(button('保存附加配置').disabled).toBe(true);
    await input(editor(), '{"a":3,"b":1}');
    await click('保存附加配置');
    expect(writes.map((request) => request.version)).toEqual([1, 2]);
    expect(stored).toEqual({ version: 3, config: { a: 3, b: 1 } });
  });

  it('keeps a rejected lifecycle action visible and actionable inside its confirmation dialog', async () => {
    await mount(<ContainerDetail id="example" />);
    await click('重启');
    const dialog = document.querySelector('[role="dialog"]')!;
    await click('确认重启', dialog);
    expect(dialog.querySelector('[role="alert"]')).not.toBeNull();
    expect(button('确认重启', dialog).disabled).toBe(false);
    await click('取消', dialog);
    expect(document.querySelector('[role="dialog"]')).toBeNull();
  });

  it.each([
    { action: 'release', before: 'running', after: 'released', label: '释放', next: '唤醒' },
    { action: 'wake', before: 'released', after: 'creating', label: '唤醒', next: '释放' },
  ])('shows $action acknowledgement and enables only valid actions before the detail read finishes', async ({ action, before, after, label, next }) => {
    const original = { id: 'example', name: 'Example', status: before, version: 1 };
    client.setQueryData(['environment', 'example'], original);
    const operation = Promise.withResolvers<Response>();
    const detail = Promise.withResolvers<Response>();
    const post = vi.fn(() => operation.promise);
    const existingFetch = fetch;
    vi.stubGlobal('fetch', vi.fn((path: string, init?: RequestInit) => {
      if (path === `/v1/containers/example/${action}` && init?.method === 'POST') return post();
      if (path === '/v1/containers/example') return detail.promise;
      return existingFetch(path, init);
    }));
    await mount(<ContainerDetail id="example" />);
    await click(label, host);
    if (action === 'release') await click('确认释放', document.querySelector('[role="dialog"]')!);
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    expect(host.textContent).toContain(`正在提交${label}请求`);
    expect(host.textContent).not.toContain(`${label}已受理`);
    expect(button(`${label}中…`, host).disabled).toBe(true);
    expect(post).toHaveBeenCalledTimes(1);
    await act(async () => operation.resolve(Response.json({ containerId: 'example', status: after }, { status: 202 })));
    await act(async () => { await delay(15); });
    expect(host.textContent).toContain(`${label}已受理`);
    expect(button(next, host).disabled).toBe(action === 'wake');
    if (action === 'wake') expect(host.textContent).toContain('准备中，自动刷新');
  });

  it('reports a rejected release inline and leaves release available after refreshing the unchanged state', async () => {
    const original = { id: 'example', name: 'Example', status: 'running', version: 1 };
    const existingFetch = fetch;
    vi.stubGlobal('fetch', vi.fn((path: string, init?: RequestInit) => {
      if (path === '/v1/containers/example/release') {
        return Promise.resolve(Response.json({ error: { code: 'CONFLICT', message: 'Worker operation in progress' } }, { status: 409 }));
      }
      if (path === '/v1/containers/example') return Promise.resolve(Response.json(original));
      return existingFetch(path, init);
    }));
    await mount(<ContainerDetail id="example" />);
    await click('释放', host);
    await click('确认释放', document.querySelector('[role="dialog"]')!);
    expect(host.querySelector('[role="alert"]')?.textContent).toContain('Worker operation in progress');
    expect(host.textContent).not.toContain('释放已受理');
    expect(button('释放', host).disabled).toBe(false);
  });

  it('confirms tab changes that discard a draft, but permits clean navigation', async () => {
    await mount(<ContainerDetail id="example" />);
    await input(editor(), '{"a":2,"b":1}');
    await click('诊断');
    expect(document.querySelector('[role="dialog"]')).not.toBeNull();
    await click('继续编辑');
    expect(host.querySelector('textarea')?.value).toBe('{"a":2,"b":1}');
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    await click('诊断');
    await click('放弃更改并离开');
    expect(host.querySelector('textarea')).toBeNull();
    await click('概览');
    editor();
    await click('诊断');
    expect(document.querySelector('[role="dialog"]')).toBeNull();
  });

  it('follows refreshed addresses when untouched and submits only an edited key', async () => {
    await mount(<Gateway />);
    await click('直接编辑');
    await refreshSlot();
    const dialog = document.querySelector('[role="dialog"]')!;
    expect(dialog.querySelector('input')?.value).toBe('https://b.example');
    expect(button('保存').disabled).toBe(true);
    await input(dialog.querySelector<HTMLInputElement>('input[type="password"]')!, 'fixture-value');
    await click('保存');
    expect(gatewayWrites).toEqual([{ apiKey: 'fixture-value' }]);
  });

  it('preserves an explicitly edited address through refresh', async () => {
    await mount(<Gateway />);
    await click('直接编辑');
    const address = document.querySelector<HTMLInputElement>('[role="dialog"] input')!;
    await input(address, 'https://draft.example');
    await refreshSlot();
    expect(address.value).toBe('https://draft.example');
    await click('保存');
    expect(gatewayWrites).toEqual([{ upstreamBaseURL: 'https://draft.example' }]);
  });
});

it('does not treat external YAML synchronization as a user edit', async () => {
  vi.spyOn(window, 'requestAnimationFrame').mockReturnValue(1);
  const onChange = vi.fn();
  await act(async () => root.render(<YamlEditor value="a: 1" onChange={onChange} ariaLabel="YAML" />));
  await act(async () => root.render(<YamlEditor value="a: 2" onChange={onChange} ariaLabel="YAML" />));
  expect(onChange).not.toHaveBeenCalled();
  const view = EditorView.findFromDOM(host.querySelector('.cm-editor')!);
  expect(view).not.toBeNull();
  await act(async () => view!.dispatch({ changes: { from: 3, to: 4, insert: '3' } }));
  expect(onChange).toHaveBeenCalledExactlyOnceWith('a: 3');
  await act(async () => view!.dispatch({ changes: { from: 3, to: 4, insert: '2' } }));
  expect(onChange).toHaveBeenLastCalledWith('a: 2');
  expect(onChange).toHaveBeenCalledTimes(2);
});

it('keeps YAML selection, scroll and undo history across save-mode changes', async () => {
  vi.spyOn(window, 'requestAnimationFrame').mockReturnValue(1);
  const base = 'a: 1\n'.repeat(100);
  const edited = `a: 2${base.slice(4)}`;
  const onChange = vi.fn();
  await act(async () => root.render(<YamlEditor value={base} onChange={onChange} ariaLabel="YAML" />));
  const editor = () => EditorView.findFromDOM(host.querySelector('.cm-editor')!)!;
  const view = editor();
  await act(async () => view.dispatch({ changes: { from: 3, to: 4, insert: '2' }, selection: { anchor: 4 }, userEvent: 'input.type' }));
  view.scrollDOM.scrollTop = 100;

  await act(async () => root.render(<YamlEditor value={edited} onChange={onChange} ariaLabel="YAML" readOnly />));
  expect(editor().state.readOnly).toBe(true);
  expect(editor().contentDOM.getAttribute('contenteditable')).toBe('false');
  await act(async () => root.render(<YamlEditor value={edited} onChange={onChange} ariaLabel="YAML" />));
  expect(editor().contentDOM.getAttribute('contenteditable')).toBe('true');
  expect(editor().state.selection.main.head).toBe(4);
  expect(editor().scrollDOM.scrollTop).toBe(100);
  await act(async () => { undo(editor()); });
  expect(onChange.mock.calls).toEqual([[edited], [base]]);
});

it('starts models.yml with an uncommented empty provider map and retains its draft across tabs', async () => {
  await mount(<OmpConfigEditor id="new" />);
  await click('models.yml');
  const models = document.querySelector<HTMLTextAreaElement>('textarea[aria-label="models.yml"]')!;
  expect(models.value).toBe('providers: {}\n');
  await input(models, 'providers:\n  example:\n    baseUrl: https://api.example.test\n');
  await click('config.yml');
  await click('models.yml');
  expect(document.querySelector<HTMLTextAreaElement>('textarea[aria-label="models.yml"]')?.value)
    .toBe('providers:\n  example:\n    baseUrl: https://api.example.test\n');
});

it.each([
  { content: 'providers:\n  imported:\n    baseUrl: https://api.example.test\n', valid: true },
  { content: '- not-a-mapping\n', valid: false },
])('imports models.yml only into the draft (valid=$valid)', async ({ content, valid }) => {
  const fetchMock = vi.mocked(fetch);
  await mount(<OmpConfigEditor id="new" />);
  await click('models.yml');
  const fileInput = host.querySelector<HTMLInputElement>('input[type="file"]');
  expect(fileInput).not.toBeNull();
  const file = new File([content], 'models.yml', { type: 'application/yaml' });
  // jsdom's File lacks the browser Blob.text() implementation.
  const read = vi.fn(async () => content);
  Object.defineProperty(file, 'text', { value: read });
  Object.defineProperty(fileInput!, 'files', { value: [file], configurable: true });
  await act(async () => fileInput!.dispatchEvent(new Event('change', { bubbles: true })));
  const field = host.querySelector<HTMLTextAreaElement>('textarea[aria-label="models.yml"]')!;
  expect(field.value).toBe(valid ? content : 'providers: {}\n');
  if (!valid) expect(host.querySelector('[role="alert"]')?.textContent).toContain('YAML');
  else {
    await act(async () => fileInput!.dispatchEvent(new Event('change', { bubbles: true })));
    expect(document.querySelector('[role="dialog"]')).not.toBeNull();
    await click('取消');
    expect(read).toHaveBeenCalledTimes(1);
    expect(field.value).toBe(content);
    const replacementContent = 'providers:\n  replacement:\n    baseUrl: https://replacement.example.test\n';
    const replacement = new File([replacementContent], 'models.yml', { type: 'application/yaml' });
    Object.defineProperty(replacement, 'text', { value: async () => replacementContent });
    Object.defineProperty(fileInput!, 'files', { value: [replacement], configurable: true });
    await act(async () => fileInput!.dispatchEvent(new Event('change', { bubbles: true })));
    expect(field.value).toBe(content);
    await click('替换内容');
    expect(field.value).toBe(replacementContent);
    expect(document.querySelector('[role="dialog"]')).toBeNull();
  }
  expect(fetchMock).not.toHaveBeenCalled();
});
