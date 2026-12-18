// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import { injectionTargets } from '@/api/containers';
import OmpInjectDialog from '@/features/agent-config/omp/OmpInjectDialog';
import { ActivateDialog } from '@/features/agent-config/codex/CatalogActivateDialog';
import { clickElement, createTestQueryClient, findButton, flush, mountRoute } from './harness';

let cleanup: (() => Promise<void>) | null = null;

afterEach(async () => {
  if (cleanup) {
    await cleanup();
    cleanup = null;
  }
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const ompProfile = {
  id: 'omp-1',
  name: 'OMP Prod',
  version: 3,
  configYAML: 'setupVersion: 2\n',
  modelsYAML: 'providers: {}\n',
  updatedAt: '2026-01-01T00:00:00Z',
};

const codexProfile = {
  id: 'codex-1',
  name: 'Codex Default',
  framework: 'codex',
  upstreamAlias: null,
  data: { entries: [] },
  updatedAt: '2026-01-01T00:00:00Z',
};

function openSelectMenu() {
  const trigger = document.body.querySelector<HTMLButtonElement>('button[aria-label="选择目标环境"]');
  if (!trigger) throw new Error('Missing target environment select trigger');
  return clickElement(trigger);
}

it('OmpInjectDialog lists only running OMP environments and invalidates stale selection on refresh', async () => {
  let containers = [
    { id: 'ctr-omp-run', name: 'OMP Running', status: 'running', agents: ['omp'] },
    { id: 'ctr-both-run', name: 'Both Running', status: 'running', agents: ['codex', 'omp'] },
    { id: 'ctr-codex-only', name: 'Codex Only', status: 'running', agents: ['codex'] },
    { id: 'ctr-omp-sleep', name: 'OMP Sleeping', status: 'sleeping', agents: ['omp'] },
  ];
  const detailCalls: string[] = [];

  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path === '/v1/containers' || path.startsWith('/v1/containers?')) return Response.json({ items: containers });
      if (path === '/v1/containers/ctr-omp-run') {
        detailCalls.push(path);
        return Response.json({
          id: 'ctr-omp-run',
          name: 'OMP Running',
          status: 'running',
          agents: ['omp'],
        });
      }
      if (path === '/v1/containers/ctr-omp-run/omp-config') {
        return Response.json({ status: 'idle' });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const client = createTestQueryClient();
  const app = await mountRoute(<OmpInjectDialog profile={ompProfile} onCancel={() => {}} />, {
    client,
    withActivity: true,
    withToast: true,
  });
  cleanup = app.unmount;
  await flush();

  await openSelectMenu();
  const menuText = document.body.textContent ?? '';
  expect(menuText).toContain('OMP Running');
  expect(menuText).toContain('Both Running');
  expect(menuText).not.toContain('Codex Only');
  expect(menuText).not.toContain('OMP Sleeping');

  const ompOption = [...document.body.querySelectorAll<HTMLButtonElement>('[role="option"]')].find((el) =>
    el.textContent?.includes('OMP Running'),
  )!;
  await clickElement(ompOption);
  await flush();
  expect(detailCalls).toEqual(['/v1/containers/ctr-omp-run']);
  expect(document.body.textContent).toContain('应用 OMP 配置');

  // Target stops on background refresh -> stale panel unmounts and no new detail query runs.
  containers = [
    { id: 'ctr-omp-run', name: 'OMP Running', status: 'sleeping', agents: ['omp'] },
    { id: 'ctr-both-run', name: 'Both Running', status: 'running', agents: ['codex', 'omp'] },
  ];
  await client.refetchQueries({ queryKey: injectionTargets.queryKey });
  await flush();

  expect(detailCalls).toEqual(['/v1/containers/ctr-omp-run']);
  const trigger = document.body.querySelector<HTMLButtonElement>('button[aria-label="选择目标环境"]')!;
  expect(trigger.textContent).toContain('选择运行中的 OMP 环境');
  expect(document.body.textContent).not.toContain('立即应用');
});

it('OmpInjectDialog distinguishes empty compatible list from container list error', async () => {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path === '/v1/containers' || path.startsWith('/v1/containers?')) {
        return Response.json({
          items: [{ id: 'ctr-codex-only', name: 'Codex Only', status: 'running', agents: ['codex'] }],
        });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const emptyApp = await mountRoute(<OmpInjectDialog profile={ompProfile} onCancel={() => {}} />, {
    withActivity: true,
    withToast: true,
  });
  cleanup = emptyApp.unmount;
  await flush();
  expect(document.body.textContent).toContain('没有运行中的 OMP 环境。');
  await emptyApp.unmount();
  cleanup = null;

  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path === '/v1/containers' || path.startsWith('/v1/containers?')) return Response.json({ error: 'backend unavailable' }, { status: 503 });
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const errApp = await mountRoute(<OmpInjectDialog profile={ompProfile} onCancel={() => {}} />, {
    withActivity: true,
    withToast: true,
  });
  cleanup = errApp.unmount;
  await flush();
  expect(document.body.textContent).not.toContain('没有运行中的 OMP 环境。');
  expect(document.body.textContent).toContain('HTTP 503');
});

it('ActivateDialog lists only running Codex environments and disables submit when target becomes invalid', async () => {
  let containers = [
    { id: 'ctr-codex-run', name: 'Codex Running', status: 'running', agents: ['codex'] },
    { id: 'ctr-omp-only', name: 'OMP Only', status: 'running', agents: ['omp'] },
    { id: 'ctr-codex-sleep', name: 'Codex Sleeping', status: 'sleeping', agents: ['codex'] },
  ];
  const activateCalls: string[] = [];

  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/v1/containers' || path.startsWith('/v1/containers?')) return Response.json({ items: containers });
      if (path.endsWith('/catalog/activate') && init?.method === 'POST') {
        activateCalls.push(path);
        return Response.json({ containerId: 'ctr-codex-run', operationId: 'op-1' }, { status: 202 });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const client = createTestQueryClient();
  const app = await mountRoute(
    <ActivateDialog profile={codexProfile} activeAlias={null} onCancel={() => {}} />,
    { client, withActivity: true, withToast: true },
  );
  cleanup = app.unmount;
  await flush();

  await openSelectMenu();
  const menuText = document.body.textContent ?? '';
  expect(menuText).toContain('Codex Running');
  expect(menuText).not.toContain('OMP Only');
  expect(menuText).not.toContain('Codex Sleeping');

  const codexOption = [...document.body.querySelectorAll<HTMLButtonElement>('[role="option"]')].find((el) =>
    el.textContent?.includes('Codex Running'),
  )!;
  await clickElement(codexOption);
  await flush();

  const submitBtn = findButton('应用模型目录', document.body);
  expect(submitBtn.disabled).toBe(false);

  // Target disappears -> selection invalidated and submit disabled.
  containers = [{ id: 'ctr-omp-only', name: 'OMP Only', status: 'running', agents: ['omp'] }];
  await client.refetchQueries({ queryKey: injectionTargets.queryKey });
  await flush();

  expect(findButton('应用模型目录', document.body).disabled).toBe(true);
  expect(document.body.textContent).toContain('没有运行中的 Codex 环境。');
  expect(activateCalls).toEqual([]);
});

it('ActivateDialog does not misreport empty state when /v1/containers fails', async () => {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      if (path === '/v1/containers' || path.startsWith('/v1/containers?')) return Response.json({ error: 'boom' }, { status: 503 });
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  const app = await mountRoute(
    <ActivateDialog profile={codexProfile} activeAlias={null} onCancel={() => {}} />,
    { withActivity: true, withToast: true },
  );
  cleanup = app.unmount;
  await flush();

  expect(document.body.textContent).toContain('读取环境失败。');
  expect(document.body.textContent).not.toContain('没有运行中的 Codex 环境。');
});
