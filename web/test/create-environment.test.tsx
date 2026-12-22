// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider, type RouterProviderProps } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setTimeout as delay } from 'node:timers/promises';
import type * as SelectMenuMod from '@/components/SelectMenu';
import CreateEnvironment from '@/features/environments/CreateEnvironment';
import ContainerDetail from '@/features/environments/ContainerDetail';

vi.mock('@/components/SelectMenu', async (importOriginal) => ({
  ...await importOriginal<typeof SelectMenuMod>(),
  SelectMenu: ({ ariaLabel, value, onChange, disabled, options }: {
    ariaLabel: string; value: string; onChange: (value: string) => void; disabled?: boolean;
    options: Array<{ value: string; label: string }>;
  }) => <select aria-label={ariaLabel} value={value} disabled={disabled} onChange={(event) => onChange(event.target.value)}>
    {options.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}
  </select>,
}));

let host: HTMLDivElement;
let root: Root;
let client: QueryClient;
let router: RouterProviderProps['router'];
let submissions: Array<{ key: string | null; body: string }>;
let uncertainStatus: number | null;
const config = { id: 'github-000000000001', name: 'Shared', login: 'fixture-account', accountId: 123,
  secretName: 'github-000000000001-oauth', credentialAvailable: true, workers: [] };
const larkConfig = { id: 'lark-000000000001', name: 'Shared Lark', appId: 'cli_fixture',
  brand: 'feishu', secretSaved: true, workers: [] };

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  host = document.createElement('div'); document.body.append(host); root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['resident-candidate'], { base: { repository: 'base', tag: 'candidate' }, agents: { codex: { repository: 'codex', tag: 'candidate' } }, ghVersion: '2.97.0', larkVersion: '1.0.99' });
  client.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  client.setQueryData(['github-configs'], { items: [config], ghVersion: '2.97.0' });
  client.setQueryData(['lark-configs'], { items: [larkConfig] });
  client.setQueryData(['omp', 'configs'], []);
  client.setQueryData(['catalog', 'profiles', 'codex'], [{ id: 'profile-live', name: 'Live', framework: 'codex', upstreamAlias: 'live' }]);
  client.setQueryData(['provided', 'bindings', 'responses'], { groups: [], activeAlias: 'live' });
  client.setQueryData(['skill-templates'], { items: [] });
  submissions = [];
  uncertainStatus = null;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers' && init?.method === 'POST') {
      const submitted = { key: new Headers(init.headers).get('Idempotency-Key'), body: String(init.body) };
      submissions.push(submitted);
      if (submissions.length === 1) {
        if (uncertainStatus !== null) return new Response(null, { status: uncertainStatus });
        throw new TypeError('accepted, but response lost');
      }
      if (submitted.key !== submissions[0].key || submitted.body !== submissions[0].body)
        return Response.json({ error: { code: 'CONFLICT', message: 'idempotency key reused' } }, { status: 409 });
      return Response.json({ containerId: 'ctr-accepted', status: 'creating' }, { status: 202 });
    }
    throw Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
  }));
  router = createMemoryRouter([
    { path: '/environments/new', element: <CreateEnvironment /> },
    { path: '/environments/ctr-accepted', element: <div>Accepted environment</div> },
  ], { initialEntries: ['/environments/new'] });
});

afterEach(async () => {
  await act(async () => root.unmount()); router.dispose(); client.clear(); host.remove();
  vi.restoreAllMocks(); vi.unstubAllGlobals();
});
async function flush() { await act(async () => { await delay(15); }); }
function submitButton() {
  const button = host.querySelector<HTMLButtonElement>('.env-create button.btn-primary');
  if (!button) throw Error('Missing create/retry button');
  return button;
}
async function changeName(value: string) {
  const input = host.querySelector<HTMLInputElement>('input[required]');
  if (!input) throw Error('Missing environment name');
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(input, value);
    input.dispatchEvent(new Event('input', { bubbles: true }));
  });
}
async function fillValidRequest() {
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  await changeName('Original environment');
  const advanced = [...host.querySelectorAll('button')].find((button) => button.textContent?.trim() === '资源与高级配置');
  if (!advanced) throw Error('Missing advanced configuration toggle');
  await act(async () => advanced.click());
  for (const [label, value] of [['Codex 模型目录', 'profile-live'], ['Lark 应用', larkConfig.id]]) {
    const select = host.querySelector<HTMLSelectElement>(`select[aria-label="${label}"]`);
    if (!select) throw Error(`Missing ${label}`);
    await act(async () => { select.value = value; select.dispatchEvent(new Event('change', { bubbles: true })); });
  }
}
async function changeDependencies() {
  await act(async () => {
    client.setQueryData(['provided', 'bindings', 'responses'], { groups: [], activeAlias: 'other' });
    client.setQueryData(['github-configs'], { items: [{ ...config, credentialAvailable: false }], ghVersion: '2.97.0' });
    client.setQueryData(['lark-configs'], { items: [{ ...larkConfig, secretSaved: false }] });
  });
  await flush();
}
it.each([false, true])('creates an OMP Worker with AP Custom only when opted in (%s), without assigning a profile', async optIn => {
  client.setQueryData(['resident-candidate'], { agents: { omp: { repository: 'omp', tag: 'candidate' } }, ghVersion: '2.97.0' });
  client.setQueryData(['omp', 'configs'], [{ id: 'omp-settings', name: 'OMP' }]);
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  await changeName('My Worker');
  const codex = host.querySelector<HTMLInputElement>('.env-agent-option input')!;
  await act(async () => codex.click());
  const enabled = [...host.querySelectorAll('label.env-agent-option')].find(el => el.textContent?.includes('Custom'))!.querySelector('input')!;
  const omp = host.querySelector<HTMLInputElement>('.env-agent-option:nth-child(2) input')!;
  expect(enabled.disabled).toBe(true);
  await act(async () => omp.click());
  await act(async () => enabled.click());
  await act(async () => omp.click());
  expect(enabled.disabled).toBe(true);
  expect(enabled.checked).toBe(false);
  await act(async () => omp.click());
  expect(enabled.disabled).toBe(false);
  expect(enabled.checked).toBe(false);
  if (optIn) await act(async () => enabled.click());
  const select = host.querySelector<HTMLSelectElement>('select[aria-label="选择 OMP 配置"]')!;
  await act(async () => { select.value = 'omp-settings'; select.dispatchEvent(new Event('change', { bubbles: true })); });
  await act(async () => submitButton().click()); await flush();
  const body = JSON.parse(submissions[0].body);
  expect(body.customEnabled ?? false).toBe(optIn);
  expect(body.agents).toEqual(['omp']);
  expect(body).not.toHaveProperty('profileId');
  expect(body).not.toHaveProperty('catalogProfileId');
});


it.each([null, 502])('shows the original request read-only and replays it despite changed dependencies (%s)', async (responseStatus) => {
  uncertainStatus = responseStatus;
  await fillValidRequest();
  expect(submitButton().disabled).toBe(false);
  await act(async () => submitButton().click()); await flush();
  await changeDependencies();
  expect(host.querySelector('[aria-label="原创建请求"]')?.textContent).toContain('Original environment');
  expect(host.querySelector('input:not([type=hidden])')).toBeNull();
  expect(submitButton().disabled).toBe(false);
  await act(async () => submitButton().click()); await flush();
  expect(submissions).toHaveLength(2);
  expect(submissions[1]).toEqual(submissions[0]);
  expect(JSON.parse(submissions[1].body)).toMatchObject({ name: 'Original environment', catalogProfileId: 'profile-live', githubConfigId: config.id, larkConfigId: larkConfig.id });
  expect(router.state.location.pathname).toBe('/environments/ctr-accepted');
});

it('still blocks a new request when its selected upstream and authorization are no longer available', async () => {
  await fillValidRequest();
  expect(submitButton().disabled).toBe(false);
  await changeDependencies();
  expect(submitButton().disabled).toBe(true);
  await act(async () => submitButton().click());
  expect(submissions).toEqual([]);
});

it('omits optional Lark even when its list fails, while still requiring GitHub', async () => {
  await fillValidRequest();
  const select = host.querySelector<HTMLSelectElement>('select[aria-label="Lark 应用"]')!;
  await act(async () => { select.value = ''; select.dispatchEvent(new Event('change', { bubbles: true })); });
  await act(async () => {
    client.getQueryCache().find({ queryKey: ['lark-configs'] })!.setState({ status: 'error', error: new Error('list unavailable') });
  });
  await flush();
  expect(submitButton().disabled).toBe(false);
  await act(async () => submitButton().click()); await flush();
  expect(JSON.parse(submissions[0].body)).not.toHaveProperty('larkConfigId');
  expect(JSON.parse(submissions[0].body).githubConfigId).toBe(config.id);
});

it('shows pending submission, then opens the acknowledged environment without waiting for its details', async () => {
  const submission = Promise.withResolvers<Response>();
  const detail = Promise.withResolvers<Response>();
  const fetcher = vi.fn((path: string, init?: RequestInit) => {
    if (path === '/v1/containers' && init?.method === 'POST') return submission.promise;
    if (path === '/v1/containers/ctr-accepted') return detail.promise;
    if (path === '/v1/instructions') return Promise.resolve(Response.json({ items: [] }));
    if (path === '/v1/auth/session') return Promise.resolve(Response.json({ id: 'test', admin: false }));
    throw Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
  });
  vi.stubGlobal('fetch', fetcher);
  router.dispose();
  router = createMemoryRouter([
    { path: '/environments/new', element: <CreateEnvironment /> },
    { path: '/environments/ctr-accepted', element: <ContainerDetail id="ctr-accepted" /> },
  ], { initialEntries: ['/environments/new'] });
  await fillValidRequest();
  await act(async () => { submitButton().click(); submitButton().click(); });
  expect(router.state.location.pathname).toBe('/environments/new');
  expect(submitButton().disabled).toBe(true);
  expect(host.textContent).not.toContain('创建已受理');
  await act(async () => submission.resolve(Response.json({ containerId: 'ctr-accepted', status: 'creating' }, { status: 202 })));
  expect(router.state.location.pathname).toBe('/environments/ctr-accepted');
  expect(host.querySelector('h2')?.textContent).toBe('Original environment');
  expect(host.textContent).toContain('创建已受理');
  expect(host.textContent).toContain('正在读取环境');
  expect(fetcher.mock.calls.filter(([path]) => path.startsWith('/v1/containers')).map(([path]) => path))
    .toEqual(['/v1/containers', '/v1/containers/ctr-accepted']);
});

it('defaults to Codex-only, preserves user selection across metadata refetch, and filters initial instructions by capability', async () => {
  client.setQueryData(['instructions'], { items: [{ id: 'ins-1', name: 'Codex Default', agent: 'codex', revision: 1, content: '# hi' }] });
  await act(async () => {
    root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>);
  });
  await flush();
  const checkboxes = () => [...host.querySelectorAll<HTMLInputElement>('.env-agent-option input[type="checkbox"]')];
  expect(checkboxes()[0]?.checked).toBe(true);
  expect(checkboxes()[1]?.checked).toBe(false);

  // User opts into OMP, then resident-agents metadata refreshes asynchronously -> selection must stay intact.
  await act(async () => checkboxes()[1]!.click());
  expect(checkboxes()[0]?.checked).toBe(true);
  expect(checkboxes()[1]?.checked).toBe(true);
  await act(async () => {
    client.setQueryData(['resident-agents'], [
      { id: 'codex', displayName: 'Codex', capabilities: { instructions: false, mcp: true, plugins: true } },
      { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
    ]);
  });
  await flush();
  expect(checkboxes()[0]?.checked).toBe(true);
  expect(checkboxes()[1]?.checked).toBe(true);

  // Open advanced options: Codex initial instruction selector must be hidden when instructions capability is false.
  const moreToggle = [...host.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
    b.textContent?.includes('资源与高级配置'),
  );
  expect(moreToggle).toBeDefined();
  await act(async () => moreToggle!.click());
  await flush();
  expect(host.querySelector('[aria-label="Codex 首次用户指令"]')).toBeNull();
  expect(host.querySelector('[aria-label="OMP 首次用户指令"]')).not.toBeNull();
});

it('blocks an otherwise submittable Codex-only creation when resident-agents fails and recovers on restore', async () => {
  await fillValidRequest();
  expect(submitButton().disabled).toBe(false);

  // Only resident-agents fails; all other inputs remain valid.
  await act(async () => {
    client.getQueryCache().find({ queryKey: ['resident-agents'] })!.setState({
      status: 'error',
      data: undefined,
      error: new Error('resident agents unavailable'),
    });
  });
  await flush();
  expect(host.textContent).toContain('resident agents unavailable');
  expect(host.querySelectorAll('.env-agent-option')).toHaveLength(0);
  expect(submitButton().disabled).toBe(true);
  await act(async () => submitButton().click());
  await flush();
  expect(submissions).toHaveLength(0);

  // Restoring metadata restores options and submit availability without losing user selection.
  await act(async () => {
    client.setQueryData(['resident-agents'], [
      { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
      { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
    ]);
  });
  await flush();
  expect(submitButton().disabled).toBe(false);
  expect(host.querySelectorAll<HTMLInputElement>('.env-agent-option input[type="checkbox"]')[0]?.checked).toBe(true);
});

it('supports inline Codex catalog generation and lists missing requirements when submit is blocked', async () => {
  client.setQueryData(['catalog', 'profiles', 'codex'], []);
  client.setQueryData(['github-configs'], { items: [], ghVersion: '2.97.0' });
  let createdProfile: Record<string, unknown> | null = null;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path.startsWith('/v1/provided-models')) {
      return Response.json({ models: [{ id: 'gpt-5.3-codex' }] });
    }
    if (path === '/v1/catalog/profiles' && init?.method === 'POST') {
      createdProfile = JSON.parse(String(init.body));
      return Response.json(createdProfile, { status: 201 });
    }
    if (path === '/v1/catalog/profiles') {
      return Response.json({ items: createdProfile ? [createdProfile] : [] });
    }
    throw Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
  }));

  await act(async () => {
    root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>);
  });
  await flush();

  expect(submitButton().disabled).toBe(true);
  expect(host.textContent).toContain('还差 3 项即可创建');
  expect(host.textContent).toContain('完成 GitHub 授权');
  expect(host.textContent).toContain('立即授权 GitHub');

  const genButton = [...host.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
    b.textContent?.includes('一键生成默认目录'),
  );
  expect(genButton).toBeDefined();
  await act(async () => genButton!.click());
  await flush();
  expect(createdProfile).not.toBeNull();
  expect(host.textContent).not.toContain('选择或生成 Codex 模型目录');
});

it('reuses existing pending GitHub configId during inline authorization instead of creating a duplicate', async () => {
  const pendingConfig = {
    id: 'github-pending-01',
    name: '默认 GitHub',
    login: '',
    accountId: 0,
    secretName: 'github-pending-01-oauth',
    credentialAvailable: false,
    workers: [],
  };
  client.setQueryData(['github-configs'], { items: [pendingConfig], ghVersion: '2.97.0' });
  let authPayload: Record<string, unknown> | null = null;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path.startsWith('/v1/github-authorizations/') && init?.method === 'PUT') {
      authPayload = JSON.parse(String(init.body));
      return Response.json({
        id: 'attempt-1',
        configId: pendingConfig.id,
        state: 'waiting',
        user_code: 'ABCD-1234',
        verification_uri: 'https://github.com/login/device',
      });
    }
    if (path.startsWith('/v1/github-authorizations/') && (!init?.method || init.method === 'GET')) {
      return Response.json({
        id: 'attempt-1',
        configId: pendingConfig.id,
        state: 'waiting',
        user_code: 'ABCD-1234',
        verification_uri: 'https://github.com/login/device',
      });
    }
    if (path.startsWith('/v1/github-authorizations/') && init?.method === 'DELETE') {
      return Response.json({ id: 'attempt-1', configId: pendingConfig.id, state: 'cancelled' });
    }
    throw Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
  }));

  await act(async () => {
    root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>);
  });
  await flush();

  const authBtn = [...host.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
    b.textContent?.includes('立即授权 GitHub'),
  );
  expect(authBtn).toBeDefined();
  await act(async () => authBtn!.click());
  await flush();

  const startBtn = [...document.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
    b.textContent?.trim() === '网页授权',
  );
  expect(startBtn).toBeDefined();
  await act(async () => startBtn!.click());
  await flush();

  expect(authPayload).toEqual({ configId: pendingConfig.id });
});
