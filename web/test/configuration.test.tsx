// @vitest-environment jsdom
import { act, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createPortal } from 'react-dom';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import ContainerDetail from '../src/pages/ContainerDetail';
import Gateway from '../src/pages/Gateway';
import OmpConfigEditor from '../src/pages/OmpConfigEditor';
import YamlEditor from '../src/YamlEditor';
import { EditorView } from '@codemirror/view';
import { gatewayKeys, PROTOCOLS } from '../src/pages/gateway-helpers';

// Only replace visual primitives; forms, routing, queries and HTTP parsing stay real.
vi.mock('../src/ui', async (importOriginal) => ({
  ...await importOriginal<typeof import('../src/ui')>(),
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
      return Response.json(stored);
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

describe('configuration draft safety', () => {
  it('keeps the draft revision through refetch and preserves the draft on 409', async () => {
    await mount(<ContainerDetail id="example" />);
    const field = editor();
    await input(field, '{"a":2,"b":1}');
    stored = { version: 2, config: { a: 1, b: 2 } };
    await click('刷新', field.closest('section')!);
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(client.getQueryData(['environment-config', 'example'])).toMatchObject({ version: 2 });
    await click('保存期望配置');
    expect(writes).toEqual([{ version: 1, config: { a: 2, b: 1 } }]);
    expect(stored).toEqual({ version: 2, config: { a: 1, b: 2 } });
    expect(field.value).toBe('{"a":2,"b":1}');
  });

  it('advances the draft baseline after a successful save', async () => {
    await mount(<ContainerDetail id="example" />);
    await input(editor(), '{"a":2,"b":1}');
    await click('保存期望配置');
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
    expect(button('保存期望配置').disabled).toBe(true);
    await input(editor(), '{"a":3,"b":1}');
    await click('保存期望配置');
    expect(writes.map((request) => request.version)).toEqual([1, 2]);
    expect(stored).toEqual({ version: 3, config: { a: 3, b: 1 } });
  });

  it('confirms tab changes that discard a draft, but permits clean navigation', async () => {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    await mount(<ContainerDetail id="example" />);
    await input(editor(), '{"a":2,"b":1}');
    await click('运行通道');
    expect(confirm).toHaveBeenCalledOnce();
    expect(host.querySelector('textarea')?.value).toBe('{"a":2,"b":1}');
    confirm.mockReturnValue(true);
    await click('运行通道');
    expect(host.querySelector('textarea')).toBeNull();
    await click('概览');
    editor();
    confirm.mockClear();
    await click('运行通道');
    expect(confirm).not.toHaveBeenCalled();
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

it('starts models.yml with an uncommented empty provider map and retains its draft across tabs', async () => {
  await mount(<OmpConfigEditor id="new" />);
  expect(host.querySelector('input[placeholder]')).toBeNull();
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
  Object.defineProperty(fileInput!, 'files', { value: [file] });
  await act(async () => fileInput!.dispatchEvent(new Event('change', { bubbles: true })));
  const field = host.querySelector<HTMLTextAreaElement>('textarea[aria-label="models.yml"]')!;
  expect(field.value).toBe(valid ? content : 'providers: {}\n');
  if (!valid) expect(host.querySelector('[role="alert"]')?.textContent).toContain('YAML');
  else {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
    await act(async () => fileInput!.dispatchEvent(new Event('change', { bubbles: true })));
    expect(confirm).toHaveBeenCalled();
    expect(read).toHaveBeenCalledTimes(1);
    expect(field.value).toBe(content);
  }
  expect(fetchMock).not.toHaveBeenCalled();
});


describe('resident update retries', () => {
  async function setup(failure: number | 'network') {
    const requests: Array<{ body: unknown; key: string | null }> = [];
    const detail = { id: 'example', name: 'Example', framework: 'codex', status: 'running', version: 1,
      resident: { combination: { agents: {} } } };
    client.setQueryData(['environment', 'example'], detail);
    client.setQueryData(['omp', 'configs'], [
      { id: 'a', name: 'Config A', version: 1 },
      { id: 'b', name: 'Config B', version: 1 },
    ]);
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/v1/containers/example/runtime-update') {
        requests.push({ body: JSON.parse(String(init?.body)), key: new Headers(init?.headers).get('Idempotency-Key') });
        if (requests.length === 1) {
          if (failure === 'network') throw new TypeError('connection lost');
          return Response.json({ error: { code: 'REJECTED', message: 'update rejected' } }, { status: failure });
        }
        return Response.json({ ...detail, version: 2 }, { status: 202 });
      }
      if (path === '/v1/containers/example') return Response.json(detail);
      throw new Error(`Unexpected request: ${path}`);
    }));
    await mount(<ContainerDetail id="example" />);
    await click('维护');
    await select('Config A（a）');
    await act(async () => host.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click());
    return requests;
  }

  function picker() {
    return host.querySelector<HTMLButtonElement>('[aria-label="整组更新的 OMP 配置"]')!;
  }

  async function select(label: string) {
    await act(async () => picker().click());
    const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')]
      .find((item) => item.textContent?.startsWith(label));
    expect(option).toBeDefined();
    await act(async () => option!.click());
  }

  it.each([400, 404, 409, 422])('allows a new selection and key after rejection (%s)', async (status) => {
    const requests = await setup(status);
    await click('更新整组');
    expect(picker().disabled).toBe(false);
    await select('Config B（b）');
    await click('更新整组');
    expect(requests.map((request) => request.body)).toEqual([
      { revision: 1, maintenance: false, ompConfigId: 'a' },
      { revision: 1, maintenance: false, ompConfigId: 'b' },
    ]);
    expect(requests[0].key).toBeTruthy();
    expect(requests[1].key).not.toBe(requests[0].key);
  });

  it.each(['network', 408, 500] as const)('locks the selection and reuses the original request after %s', async (failure) => {
    const requests = await setup(failure);
    await click('更新整组');
    expect(picker().disabled).toBe(true);
    expect(picker().textContent).toContain('Config A（a）');
    expect(host.textContent).toContain('更新结果未知');
    await click('重试同一次更新');
    expect(requests).toHaveLength(2);
    expect(requests[1]).toEqual(requests[0]);
    expect(requests[0].key).toBeTruthy();
    expect(picker().disabled).toBe(false);
  });
});
