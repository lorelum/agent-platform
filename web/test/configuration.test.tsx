// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createPortal } from 'react-dom';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AssemblyFeedback } from '@/app/AssemblyFeedback';
import { ToastProvider } from '@/components/Feedback';
import ContainerDetail from '@/features/environments/ContainerDetail';
import { RuntimeUpdatePanel } from '@/features/environments/RuntimeUpdatePanel';
import Gateway from '@/features/gateway/Gateway';
import OmpConfigEditor from '@/features/agent-config/omp/OmpConfigEditor';
import MCP from '@/features/resources/mcp/MCP';
import { MCPPanel } from '@/features/resources/mcp/MCPPanel';
import Plugins from '@/features/resources/plugins/Plugins';
import { PluginPanel } from '@/features/resources/plugins/PluginPanel';
import YamlEditor from '@/components/YamlEditorImpl';
import { EditorView } from '@codemirror/view';
import { undo } from '@codemirror/commands';
import { gatewayKeys } from '@/features/gateway/gateway-helpers';

// Only replace visual primitives; forms, routing, queries and HTTP parsing stay real.
vi.mock('@/components/YamlEditor', () => ({
  YamlEditor: ({ value, onChange, ariaLabel, readOnly }: { value: string; onChange: (value: string) => void; ariaLabel: string; readOnly?: boolean }) =>
    <textarea aria-label={ariaLabel} readOnly={readOnly} value={value} onChange={(event) => onChange(event.target.value)} />,
}));
vi.mock('@/components/Overlay', async (importOriginal) => ({
  ...await importOriginal<typeof import('@/components/Overlay')>(),
  Dialog: ({ title, children }: { title: string; children: ReactNode }) =>
    createPortal(<section role="dialog" aria-label={title}>{children}</section>, document.body),
}));

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: ReturnType<typeof createMemoryRouter> | undefined;
let gatewayWrites: Array<Record<string, string>>;
const slot = { upstreamBaseURL: 'https://a.example', generation: 1, apiKey: { configured: true, fingerprint: 'fixture' } };
let activeSlot = slot;
const makeOverview = (responsesSlot = activeSlot) => ({
  groups: [],
  protocols: {
    responses: { config: responsesSlot, activeAlias: null },
    chat: { config: slot, activeAlias: null },
    messages: { config: slot, activeAlias: null },
  },
});

beforeEach(() => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  router = undefined;
  host = document.createElement('div');
  document.body.append(host);
  root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } });
  gatewayWrites = [];
  activeSlot = slot;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers/example' && init?.method === 'POST') {
      return Response.json({ error: { code: 'INVALID_STATE', message: 'restart requires running status' } }, { status: 409 });
    }
    if (path === '/v1/gateway/protocols/responses/config' && init?.method === 'PUT') {
      const request = JSON.parse(String(init.body));
      gatewayWrites.push(request);
      activeSlot = { ...activeSlot, upstreamBaseURL: request.upstreamBaseURL ?? activeSlot.upstreamBaseURL, generation: activeSlot.generation + 1 };
      return Response.json(activeSlot);
    }
    if ((!init?.method || init.method === 'GET') && path === '/v1/gateway/overview') {
      return Response.json(makeOverview(activeSlot));
    }
    throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
  }));
  client.setQueryData(['environment', 'example'], { id: 'example', name: 'Example', framework: 'codex', status: 'running', version: 1 });
  client.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  client.setQueryData(gatewayKeys.overview, makeOverview(slot));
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
  const row = host.querySelector<HTMLElement>(`li.resource-row[data-agent="${agent}"]`)!;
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

async function refreshSlot() {
  activeSlot = { ...slot, upstreamBaseURL: 'https://b.example', generation: 2 };
  await act(async () => {
    client.setQueryData(gatewayKeys.overview, makeOverview(activeSlot));
  });
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
}

it('applies a private MCP with reload once and does not offer resend after an unknown result', async () => {
  const source = { id: 'mcp-private', name: 'Private fixture', revision: 2, enabled: false, transport: 'http', url: 'https://fixture.example' };
  client.setQueryData(['mcp-sources'], { items: [source] });
  client.setQueryData(['session'], { id: 'operator', admin: false });
  client.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  client.setQueryData(['containers', 'injection-targets'], [{ id: 'example', name: 'Example', status: 'running', agents: ['omp'] }]);
  const baseFetch = fetch;
  const path = '/v1/containers/example/mcp';
  const posts: Array<{ path: string; body: unknown }> = [];
  vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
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
    expect(connectionRequests).toEqual([]);

    await click('连接 Paseo', host);
    const dialog = document.querySelector('[role="dialog"]')!;
    expect(connectionRequests).toEqual([expect.objectContaining({ credentials: 'same-origin', cache: 'no-store' })]);
    await click('手动填写连接参数（地址、SSL 与密码）', dialog);
    expect(dialog.textContent).toContain(`Paseo Desktop：${sslChoice}`);
    expect(dialog.querySelector<HTMLInputElement>('input[type="password"]')?.value).toBe(password);
    await act(async () => dialog.querySelector<HTMLButtonElement>('[aria-label="复制连接地址"]')!.click());
    expect(writeText.mock.calls).toEqual([[authority]]);

    await click('关闭', dialog);
    expect(document.querySelector('#connection-password')).toBeNull();
    await click('连接 Paseo', host);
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
    const pending = '正在同步运行通道';

    await mount(<ContainerDetail id="example" />);
    const title = host.querySelector('.env-title-row')!;
    const runtime = host.querySelector('[aria-label="运行版本"]')!;
    expect(title.textContent).toContain('已休眠');
    await waitForText(runtime, '实例尚未完全停止');
    expect(runtime.textContent).not.toContain(pending);

    await click('唤醒', host.querySelector('.env-identity-actions')!);
    await waitForText(title, '启动中');
    await waitForText(runtime, '正在更新');
    expect(runtime.textContent).not.toContain('实例尚未完全停止');
    expect(runtime.textContent).not.toContain(pending);

    await click('检查更新与镜像详情', runtime);
    const diagRuntime = await vi.waitFor(() => {
      const panel = host.querySelector('[aria-label="运行版本"]');
      if (!panel || !panel.textContent?.includes('刷新运行结果')) throw new Error('Waiting for diagnostics runtime panel');
      return panel;
    });

    observed = { state: 'updating', reason: 'bridge_target_pending' };
    await click('刷新运行结果', diagRuntime);
    await waitForText(diagRuntime, pending);

    observed = { state: 'complete' };
    await click('刷新运行结果', diagRuntime);
    await waitForText(diagRuntime, '已就绪');
    expect(diagRuntime.textContent).not.toContain(pending);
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
  await waitForText('已就绪');
  expect(runtime.querySelector('[role="alert"]')).toBeNull();
  expect(readStatus).toHaveBeenCalledTimes(3);
}, 12000);

describe('lifecycle & gateway draft safety', () => {
  it('confirms restart before posting and surfaces rejection in the dialog while keeping restart actionable', async () => {
    const fetchMock = vi.mocked(fetch);
    await mount(<ContainerDetail id="example" />);
    await click('重启', host);
    const dialog = document.querySelector('[role="dialog"]');
    expect(dialog).not.toBeNull();
    expect(fetchMock.mock.calls.some(([path, init]) => path === '/v1/containers/example' && init?.method === 'POST')).toBe(false);

    await click('确认重启', dialog!);
    expect(dialog!.querySelector('[role="alert"]')).not.toBeNull();
    await click('取消', dialog!);
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    expect(button('重启', host).disabled).toBe(false);
  });

  it.each([
    { action: 'release', before: 'running', after: 'released', label: '休眠', confirmLabel: '确认休眠', next: '唤醒' },
    { action: 'wake', before: 'released', after: 'creating', label: '唤醒', confirmLabel: null, next: '休眠' },
  ])('shows $action acknowledgement and enables only valid actions before the detail read finishes', async ({ action, before, after, label, confirmLabel, next }) => {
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
    if (confirmLabel) {
      const dialog = document.querySelector('[role="dialog"]');
      expect(dialog).not.toBeNull();
      expect(post).not.toHaveBeenCalled();
      await click(confirmLabel, dialog!);
    } else {
      expect(document.querySelector('[role="dialog"]')).toBeNull();
    }
    expect(host.textContent).toContain(`正在提交${label}请求`);
    expect(host.textContent).not.toContain(`${label}已受理`);
    expect(button(`${label}中…`, host).disabled).toBe(true);
    expect(post).toHaveBeenCalledTimes(1);
    await act(async () => operation.resolve(Response.json({ containerId: 'example', status: after }, { status: 202 })));
    await act(async () => { await delay(15); });
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    expect(host.textContent).toContain(`${label}已受理`);
    expect(button(next, host).disabled).toBe(action === 'wake');
    if (action === 'wake') expect(host.textContent).toContain('启动中，自动刷新');
  });

  it('reports a rejected release in the dialog and leaves release available after refreshing the unchanged state', async () => {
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
    await click('休眠', host);
    const dialog = document.querySelector('[role="dialog"]')!;
    await click('确认休眠', dialog);
    expect(dialog.querySelector('[role="alert"]')?.textContent).toContain('Worker operation in progress');
    expect(host.textContent).not.toContain('休眠已受理');
    await click('取消', dialog);
    expect(button('休眠', host).disabled).toBe(false);
  });

  it('requires confirmation in ConfirmDialog before permanently purging a released environment', async () => {
    client.setQueryData(['environment', 'example'], { id: 'example', name: 'Example', status: 'released', version: 1 });
    const deletes: string[] = [];
    const existingFetch = fetch;
    vi.stubGlobal('fetch', vi.fn((path: string, init?: RequestInit) => {
      if (init?.method === 'DELETE') {
        deletes.push(path);
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (path === '/v1/containers/example/runtime-update-status') {
        return Promise.resolve(Response.json({ revision: 1, state: 'released', pods: [], readyPods: 0, desiredReplicas: 0, templateMatches: true, runtimeMatches: false }));
      }
      return existingFetch(path, init);
    }));
    const activeRouter = createMemoryRouter([
      { path: '/environments/:id', element: <ContainerDetail id="example" /> },
      { path: '/environments', element: <div>Environment list</div> },
    ], { initialEntries: ['/environments/example'] });
    router = activeRouter;
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={activeRouter} /></QueryClientProvider>));

    await click('永久删除', host);
    const dialog = document.querySelector('[role="dialog"]');
    expect(dialog).not.toBeNull();
    expect(dialog!.textContent).toContain('永久删除「Example」？');
    expect(deletes).toEqual([]);

    await click('取消', dialog!);
    expect(document.querySelector('[role="dialog"]')).toBeNull();
    expect(deletes).toEqual([]);

    await click('永久删除', host);
    await click('确认永久删除', document.querySelector('[role="dialog"]')!);
    expect(deletes).toEqual(['/v1/containers/example?confirm=example']);
  });

  it('keeps the persistent lifecycleResultUnknown inline warning visible inside AssemblyFeedback and ToastProvider', async () => {
    client.setQueryData(['environment', 'example'], { id: 'example', name: 'Example', status: 'released', version: 1 });
    const existingFetch = fetch;
    vi.stubGlobal('fetch', vi.fn((path: string, init?: RequestInit) => {
      if (path === '/v1/containers/example/wake' && init?.method === 'POST') {
        return Promise.resolve(Response.json({ error: { code: 'INTERNAL', message: 'gateway timeout' } }, { status: 503 }));
      }
      if (path === '/v1/containers/example') {
        return Promise.resolve(Response.json({ id: 'example', name: 'Example', status: 'released', version: 1 }));
      }
      if (path === '/v1/containers/example/runtime-update-status') {
        return Promise.resolve(Response.json({ revision: 1, state: 'released', pods: [], readyPods: 0, desiredReplicas: 0, templateMatches: true, runtimeMatches: false }));
      }
      return existingFetch(path, init);
    }));
    await mount(
      <ToastProvider>
        <AssemblyFeedback scope="owned" pageClient={client}>
          <ContainerDetail id="example" />
        </AssemblyFeedback>
      </ToastProvider>,
    );

    await click('唤醒', host.querySelector('.env-identity-actions')!);
    expect(host.querySelector('p[role="status"]')?.textContent).toContain('操作结果未确认，请核对刷新后的生命周期再决定是否重试');
  });

  it('loads the gateway routes tab with a single overview request', async () => {
    client.removeQueries({ queryKey: ['gateway'] });
    const fetchMock = vi.mocked(fetch);
    fetchMock.mockClear();
    await mount(<Gateway />);
    await vi.waitFor(async () => {
      await act(async () => { await delay(10); });
      expect(host.textContent).toContain('https://a.example');
    });
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual(['/v1/gateway/overview']);
  });

  it('follows refreshed addresses when untouched and submits only an edited key', async () => {
    await mount(<Gateway />);
    await click('手动覆盖');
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
    await click('手动覆盖');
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
    const replacementContent = 'providers:\n  replacement:\n    baseUrl: https://replacement.example.test\n';
    const replacement = new File([replacementContent], 'models.yml', { type: 'application/yaml' });
    Object.defineProperty(replacement, 'text', { value: async () => replacementContent });
    Object.defineProperty(fileInput!, 'files', { value: [replacement], configurable: true });
    await act(async () => fileInput!.dispatchEvent(new Event('change', { bubbles: true })));
    expect(field.value).toBe(replacementContent);
    expect(document.querySelector('[role="dialog"]')).toBeNull();
  }
  expect(fetchMock).not.toHaveBeenCalled();
});

it('shows metadata load error instead of empty environments in MCP apply and recovers on retry', async () => {
  const source = { id: 'mcp-retry', name: 'Retry fixture', revision: 1, enabled: true, transport: 'http', url: 'https://fixture.example' };
  client.removeQueries({ queryKey: ['resident-agents'] });
  client.setQueryData(['mcp-sources'], { items: [source] });
  client.setQueryData(['session'], { id: 'operator', admin: false });
  client.setQueryData(['containers', 'injection-targets'], [{ id: 'example', name: 'Example', status: 'running', agents: ['codex'] }]);

  let attempts = 0;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url === '/v1/resident-agents') {
      attempts += 1;
      if (attempts === 1) {
        return Response.json({ error: { code: 'INTERNAL', message: 'metadata failed' } }, { status: 503 });
      }
      return Response.json({
        items: [
          { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
          { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
        ],
      });
    }
    throw new Error(`Unexpected request: ${url}`);
  }));

  await mount(<MCP />);
  await click('应用', host);
  await act(async () => { await delay(10); });
  const dialog = document.querySelector('[role="dialog"]')!;
  expect(dialog.textContent).toContain('metadata failed');
  expect(dialog.textContent).not.toContain('暂无可用环境');

  await click('重试加载', dialog);
  await act(async () => { await delay(10); });
  await act(async () => dialog.querySelector<HTMLButtonElement>('[aria-label="MCP 应用目标环境"]')!.click());
  const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((item) => item.textContent?.trim() === 'Example');
  expect(option).toBeDefined();
});

it('recovers Plugins list when refreshing after metadata error and prevents submitting disabled plugin agent', async () => {
  client.removeQueries({ queryKey: ['resident-agents'] });
  client.setQueryData(['session'], { id: 'operator', admin: false });

  let agentAttempts = 0;
  const postedBodies: unknown[] = [];
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    if (url === '/v1/resident-agents') {
      agentAttempts += 1;
      if (agentAttempts === 1) {
        return Response.json({ error: { code: 'INTERNAL', message: 'agents metadata down' } }, { status: 503 });
      }
      return Response.json({
        items: [
          { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: false } },
          { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
        ],
      });
    }
    if (url === '/v1/plugin-sources?agent=omp' && (!init?.method || init.method === 'GET')) {
      return Response.json({ items: [] });
    }
    if (url.startsWith('/v1/public-resources')) {
      return Response.json({ items: [] });
    }
    if (url === '/v1/plugin-sources' && init?.method === 'POST') {
      postedBodies.push(JSON.parse(String(init.body)));
      return Response.json({ id: 'src-1', agent: 'omp', url: 'npm:demo@1.0.0', plugins: [] }, { status: 201 });
    }
    throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${url}`);
  }));

  await mount(<Plugins />);
  await act(async () => { await delay(10); });
  expect(host.textContent).toContain('agents metadata down');

  const refreshBtn = host.querySelector<HTMLButtonElement>('button[aria-label="刷新 Plugin 列表"]')!;
  await act(async () => refreshBtn.click());
  await act(async () => { await delay(20); });
  expect(agentAttempts).toBe(2);

  await click('添加 Plugin', host);
  const dialog = document.querySelector('[role="dialog"]')!;
  const input = dialog.querySelector<HTMLInputElement>('input[type="text"]')!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(input, 'npm:demo@1.0.0');
    input.dispatchEvent(new Event('input', { bubbles: true }));
    input.dispatchEvent(new Event('change', { bubbles: true }));
  });
  await click('添加', dialog);
  await act(async () => { await delay(10); });
  expect(postedBodies).toEqual([{ agent: 'omp', url: 'npm:demo@1.0.0' }]);
});

it('shows metadata error instead of empty-agent state in instance MCPPanel and recovers on refresh', async () => {
  client.removeQueries({ queryKey: ['resident-agents'] });
  const source = { id: 'mcp-1', name: 'Workspace MCP', revision: 1, enabled: true, transport: 'http', url: 'https://mcp.example' };
  let agentAttempts = 0;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url === '/v1/resident-agents') {
      agentAttempts += 1;
      if (agentAttempts === 1) {
        return Response.json({ error: { code: 'INTERNAL', message: 'mcp panel metadata failed' } }, { status: 503 });
      }
      return Response.json({
        items: [
          { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
          { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
        ],
      });
    }
    if (url === '/v1/mcp-sources') return Response.json({ items: [source] });
    if (url === '/v1/containers/example/mcp') {
      return Response.json({ snapshot: { agents: { codex: [source], omp: [] } }, operation: { status: 'completed' } });
    }
    if (url === '/v1/containers/example/mcp/native') {
      return Response.json({
        agents: {
          codex: { status: 'current', entries: [{ name: source.id, source: 'platform', state: 'current', supported: true }] },
          omp: { status: 'current', entries: [] },
        },
      });
    }
    throw new Error(`Unexpected request: ${url}`);
  }));

  await mount(<MCPPanel id="example" running agents={['codex', 'omp']} />);
  await act(async () => { await delay(15); });
  expect(host.textContent).toContain('mcp panel metadata failed');
  expect(host.textContent).not.toContain('没有可配置的 Agent');

  const refreshBtn = host.querySelector<HTMLButtonElement>('button[aria-label="刷新 MCP 状态"]')!;
  await act(async () => refreshBtn.click());
  await act(async () => { await delay(15); });
  expect(agentAttempts).toBe(2);
  expect(host.querySelector('[aria-label="MCP 目标 Agent"]')).not.toBeNull();
  expect(host.textContent).toContain('Workspace MCP');
});

it('shows metadata error instead of empty-agent state in instance PluginPanel and recovers on refresh', async () => {
  client.removeQueries({ queryKey: ['resident-agents'] });
  let agentAttempts = 0;
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url === '/v1/resident-agents') {
      agentAttempts += 1;
      if (agentAttempts === 1) {
        return Response.json({ error: { code: 'INTERNAL', message: 'plugin panel metadata failed' } }, { status: 503 });
      }
      return Response.json({
        items: [
          { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
          { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
        ],
      });
    }
    if (url === '/v1/containers/example/plugins/codex') {
      return Response.json({
        agent: 'codex',
        scope: 'user',
        sources: [],
        plugins: [{ id: 'demo-plugin', name: 'Demo Plugin', source: 'demo', version: '1.0.0', scope: 'user', origin: 'native', recovery: 'persistent' }],
        hooks: [],
        busy: false,
        hookDiscovery: 'succeeded',
      });
    }
    throw new Error(`Unexpected request: ${url}`);
  }));

  await mount(<PluginPanel id="example" running agents={['codex']} />);
  await act(async () => { await delay(15); });
  expect(host.textContent).toContain('plugin panel metadata failed');
  expect(host.textContent).not.toContain('没有可配置的 Agent');

  const refreshBtn = host.querySelector<HTMLButtonElement>('button[aria-label="刷新 Plugin 和 Hook"]')!;
  await act(async () => refreshBtn.click());
  await act(async () => { await delay(20); });
  expect(agentAttempts).toBe(2);
  expect(host.textContent).toContain('Demo Plugin');
});
