// @vitest-environment jsdom
import { act } from 'react';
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
  await clickElement(findButton('修改密码并退出', document));
  await flush();

  expect(requests.some((r) => r.path === '/v1/account/password' && r.method === 'POST')).toBe(true);
});

it('lists users and toggles disable status directly without confirmation dialogs in Users', async () => {
  const requests: Array<{ path: string; method?: string }> = [];
  const list = [
    { id: 'u-1', username: 'alex.chen', admin: true, enabled: true, mustChangePassword: false, createdAt: '2026-10-01T00:00:00Z' },
    { id: 'u-2', username: 'lin.wei', admin: false, enabled: true, mustChangePassword: false, createdAt: '2026-11-01T00:00:00Z' },
  ];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    requests.push({ path, method: init?.method });
    if (path === '/v1/users' && !init?.method) return Response.json({ items: list });
    if (path === '/v1/users/u-2' && init?.method === 'PATCH') {
      return Response.json({ account: { ...list[1], enabled: false }, workers: [] });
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

  expect(document.querySelector('[role="dialog"]')).toBeNull();
  expect(requests.some((r) => r.path === '/v1/users/u-2' && r.method === 'PATCH')).toBe(true);
});

it('imports YAML file directly into draft without confirmation dialog and supports credentials reveal in OmpConfigEditor', async () => {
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

  // Reveal credentials shows warning banner and plaintext in memory only
  await clickElement(findButton('显示凭据', app.host));
  await flush();
  expect(calls).toContain('/v1/omp-configs/omp-1?credentials=include');
  expect(app.host.textContent).toContain('凭据明文只在本页内存中');

  // Switch to models.yml and verify plaintext loaded
  await clickElement(findButton('models.yml', app.host));
  const editor = app.host.querySelector<HTMLTextAreaElement>('textarea[aria-label="models.yml"]')!;
  expect(editor.value).toContain('plain-test-key');

  // Import file replaces draft directly with zero confirmation modal
  const fileInput = app.host.querySelector<HTMLInputElement>('input[type="file"]')!;
  const imported = { text: async () => 'providers:\n  openai:\n    baseUrl: https://api.example/v1\n' } as unknown as File;
  Object.defineProperty(fileInput, 'files', { value: [imported], configurable: true });
  await act(async () => {
    fileInput.dispatchEvent(new Event('change', { bubbles: true }));
  });
  await flush();

  expect(document.querySelector('[role="dialog"]')).toBeNull();
  expect(editor.value).toContain('https://api.example/v1');
});
