// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import { AccountSettings, Users } from '@/features/accounts/Accounts';
import OmpConfigEditor from '@/features/agent-config/omp/OmpConfigEditor';
import { clickElement, createTestQueryClient, findButton, flush, mountRoute, setInputValue } from './harness';

vi.mock('@/components/YamlEditor', () => ({
  YamlEditor: ({ value, onChange, ariaLabel, readOnly }: {
    value: string; onChange: (value: string) => void; ariaLabel: string; readOnly?: boolean;
  }) => (
    <textarea
      aria-label={ariaLabel}
      readOnly={readOnly}
      value={value}
      onChange={(event) => onChange(event.target.value)}
    />
  ),
}));

let cleanup: (() => Promise<void>) | null = null;

afterEach(async () => {
  if (cleanup) {
    await cleanup();
    cleanup = null;
  }
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it('displays account ID openly and submits password update in AccountSettings', async () => {
  const requests: Array<{ path: string; method?: string; body?: unknown }> = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    requests.push({ path, method: init?.method, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    if (path === '/v1/account/password' && init?.method === 'POST') {
      return new Response(null, { status: 204 });
    }
    if (path === '/v1/auth/session') {
      return Response.json({ id: 'u-alex', username: 'alex.chen', admin: true, enabled: true, mustChangePassword: false });
    }
    throw new Error(`Unexpected request: ${path}`);
  }));

  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'u-alex', username: 'alex.chen', admin: true, enabled: true, mustChangePassword: false });
  const app = await mountRoute(<AccountSettings />, { client, withToast: true });
  cleanup = app.unmount;

  expect(app.host.textContent).toContain('u-alex');
  expect(app.host.textContent).toContain('alex.chen');

  await clickElement(findButton('修改密码', app.host));
  await flush();

  const inputs = [...document.querySelectorAll<HTMLInputElement>('input[type="password"]')];
  expect(inputs.length).toBeGreaterThanOrEqual(3);
  await setInputValue(inputs[0]!, 'old-secret-123');
  await setInputValue(inputs[1]!, 'new-secret-456');
  await setInputValue(inputs[2]!, 'new-secret-456');
  await clickElement(findButton('保存新密码', document));
  await flush();

  expect(requests.some((r) => r.path === '/v1/account/password' && r.method === 'POST')).toBe(true);
  expect(requests.some((r) => r.path === '/v1/auth/session')).toBe(true);
  expect(document.querySelector('[role="dialog"]')).toBeNull();
});

it('keeps session active and navigates to /environments after forced first-time password change', async () => {
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/account/password' && init?.method === 'POST') {
      return new Response(null, { status: 204 });
    }
    if (path === '/v1/auth/session') {
      return Response.json({ id: 'u-new', username: 'new.user', admin: false, enabled: true, mustChangePassword: false });
    }
    throw new Error(`Unexpected request: ${path}`);
  }));

  const client = createTestQueryClient();
  client.setQueryData(['session'], { id: 'u-new', username: 'new.user', admin: false, enabled: true, mustChangePassword: true });
  const app = await mountRoute(null, {
    client,
    withToast: true,
    routes: [
      { path: '/account', element: <AccountSettings /> },
      { path: '/environments', element: <div>Environments landing</div> },
    ],
    initialEntries: ['/account'],
  });
  cleanup = app.unmount;

  await clickElement(findButton('修改密码', app.host));
  await flush();
  const inputs = [...document.querySelectorAll<HTMLInputElement>('input[type="password"]')];
  await setInputValue(inputs[0]!, 'temp-pass-123456');
  await setInputValue(inputs[1]!, 'personal-pass-789');
  await setInputValue(inputs[2]!, 'personal-pass-789');
  await clickElement(findButton('保存新密码', document));
  await flush();

  expect(app.router.state.location.pathname).toBe('/environments');
  expect(client.getQueryData(['session'])).toMatchObject({ id: 'u-new', mustChangePassword: false });
});

it('confirms before disabling a user and transitions in-place to worker effects without stacking dialogs', async () => {
  const requests: Array<{ path: string; method?: string; body?: unknown }> = [];
  const list = [
    { id: 'u-1', username: 'alex.chen', admin: true, enabled: true, mustChangePassword: false, createdAt: '2026-10-01T00:00:00Z' },
    { id: 'u-2', username: 'lin.wei', admin: false, enabled: true, mustChangePassword: false, createdAt: '2026-11-01T00:00:00Z' },
  ];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    requests.push({ path, method: init?.method, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    if (path === '/v1/users' && !init?.method) return Response.json({ items: list });
    if (path === '/v1/users/u-2' && init?.method === 'PATCH') {
      return Response.json({
        user: { ...list[1], enabled: false },
        workers: [{ id: 'w-lin-1', outcome: 'accepted', status: 'released', scale: 'requested', restorePending: true }],
      });
    }
    throw new Error(`Unexpected request: ${path}`);
  }));

  const client = createTestQueryClient();
  client.setQueryData(['session'], list[0]);
  const app = await mountRoute(<Users />, { client, withToast: true });
  cleanup = app.unmount;
  await flush();

  expect(app.host.textContent).toContain('lin.wei');
  const linRow = [...app.host.querySelectorAll('tbody tr')].find((row) => row.textContent?.includes('lin.wei'))!;
  await clickElement(findButton('禁用', linRow));
  await flush();

  expect(document.querySelectorAll('[role="dialog"]')).toHaveLength(1);
  expect(requests.some((r) => r.path === '/v1/users/u-2' && r.method === 'PATCH')).toBe(false);

  await clickElement(findButton('取消', document.querySelector('[role="dialog"]')!));
  await flush();
  expect(document.querySelector('[role="dialog"]')).toBeNull();
  expect(requests.some((r) => r.path === '/v1/users/u-2' && r.method === 'PATCH')).toBe(false);

  await clickElement(findButton('禁用', linRow));
  await flush();
  await clickElement(findButton('确认禁用', document.querySelector('[role="dialog"]')!));
  await flush();

  expect(requests.some((r) => r.path === '/v1/users/u-2' && r.method === 'PATCH')).toBe(true);
  expect(document.querySelectorAll('[role="dialog"]')).toHaveLength(1);
  const dialog = document.querySelector('[role="dialog"]')!;
  expect(dialog.textContent).toContain('账号已禁用');
  expect(dialog.textContent).toContain('w-lin-1');
});

it('confirms before resetting a user password and transitions in-place to the issued temporary password', async () => {
  const requests: Array<{ path: string; method?: string }> = [];
  const list = [
    { id: 'u-1', username: 'alex.chen', admin: true, enabled: true, mustChangePassword: false, createdAt: '2026-10-01T00:00:00Z' },
    { id: 'u-2', username: 'lin.wei', admin: false, enabled: true, mustChangePassword: false, createdAt: '2026-11-01T00:00:00Z' },
  ];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    requests.push({ path, method: init?.method });
    if (path === '/v1/users' && !init?.method) return Response.json({ items: list });
    if (path === '/v1/users/u-2/password' && init?.method === 'POST') {
      return Response.json({ user: { ...list[1], mustChangePassword: true }, temporaryPassword: 'temp-pass-fixture-99' });
    }
    throw new Error(`Unexpected request: ${path}`);
  }));

  const client = createTestQueryClient();
  client.setQueryData(['session'], list[0]);
  const app = await mountRoute(<Users />, { client, withToast: true });
  cleanup = app.unmount;
  await flush();

  const linRow = [...app.host.querySelectorAll('tbody tr')].find((row) => row.textContent?.includes('lin.wei'))!;
  await clickElement(findButton('重置密码', linRow));
  await flush();

  expect(document.querySelectorAll('[role="dialog"]')).toHaveLength(1);
  expect(requests.some((r) => r.path === '/v1/users/u-2/password' && r.method === 'POST')).toBe(false);

  await clickElement(findButton('确认重置密码', document.querySelector('[role="dialog"]')!));
  await flush();

  expect(requests.some((r) => r.path === '/v1/users/u-2/password' && r.method === 'POST')).toBe(true);
  expect(document.querySelectorAll('[role="dialog"]')).toHaveLength(1);
  const tempInput = document.querySelector<HTMLInputElement>('input[aria-label="临时密码"]');
  expect(tempInput?.value).toBe('temp-pass-fixture-99');
});

it('reveals and hides credentials in memory in OmpConfigEditor', async () => {
  const calls: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    calls.push(path);
    if (path === '/v1/omp-configs/omp-1') {
      return Response.json({
        id: 'omp-1',
        name: 'Prod OMP',
        version: 2,
        configYAML: 'setupVersion: 2\n',
        modelsYAML: 'providers:\n  anthropic:\n    apiKey: "***"\n',
      });
    }
    if (path === '/v1/omp-configs/omp-1?credentials=include') {
      return Response.json({
        id: 'omp-1',
        name: 'Prod OMP',
        version: 2,
        configYAML: 'setupVersion: 2\n',
        modelsYAML: 'providers:\n  anthropic:\n    apiKey: "plain-test-key"\n',
      });
    }
    throw new Error(`Unexpected request: ${path}`);
  }));

  const app = await mountRoute(<OmpConfigEditor id="omp-1" />, { withToast: true });
  cleanup = app.unmount;
  await flush();

  await clickElement(findButton('显示凭据', app.host));
  await flush();
  expect(calls).toContain('/v1/omp-configs/omp-1?credentials=include');
  expect(app.host.textContent).toContain('凭据明文只在本页内存中');

  await clickElement(findButton('models.yml', app.host));
  const editor = app.host.querySelector<HTMLTextAreaElement>('textarea[aria-label="models.yml"]')!;
  expect(editor.value).toContain('plain-test-key');

  await clickElement(findButton('隐藏凭据', app.host));
  await flush();
  expect(app.host.textContent).not.toContain('凭据明文只在本页内存中');
  const maskedEditor = app.host.querySelector<HTMLTextAreaElement>('textarea[aria-label="models.yml"]')!;
  expect(maskedEditor.value).toContain('***');
  expect(maskedEditor.value).not.toContain('plain-test-key');
});
