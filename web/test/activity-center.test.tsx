// @vitest-environment jsdom
import { act } from 'react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { clearStoredActivity, useAssemblyFeedback, useOptionalAssemblyFeedback } from '@/app/AssemblyFeedback';
import { useToast } from '@/components/Feedback';
import Instructions from '@/features/resources/instructions/Instructions';
import { InstructionsPanel } from '@/features/resources/instructions/InstructionsPanel';
import MCP from '@/features/resources/mcp/MCP';
import { MCPPanel } from '@/features/resources/mcp/MCPPanel';
import { PluginPanel } from '@/features/resources/plugins/PluginPanel';
import { ResourceWorkspace } from '@/features/resources/ResourceLibrary';
import { clickElement, createTestQueryClient, findButton, mountRoute } from './harness';

let cleanup: (() => Promise<void>) | null = null;

beforeEach(() => {
  window.sessionStorage.clear();
});

afterEach(async () => {
  if (cleanup) {
    await cleanup();
    cleanup = null;
  }
  window.sessionStorage.clear();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function ActivityDriver({ onReread }: { onReread?: () => void }) {
  const feedback = useAssemblyFeedback();
  const toast = useToast();
  return (
    <div>
      <button
        type="button"
        onClick={() =>
          feedback.report({
            kind: 'instructions',
            workerId: 'env-1',
            workerName: 'core-api',
            operationId: 'op-ok-1',
            label: 'OMP 用户指令',
            outcome: { status: 'succeeded', reason: '已写入 AGENTS.md' },
          })
        }
      >
        report-ok
      </button>
      <button
        type="button"
        onClick={() =>
          feedback.report({
            kind: 'instructions',
            workerId: 'env-1',
            workerName: 'core-api',
            operationId: 'op-fail-1',
            label: '清除 OMP 用户指令',
            outcome: { status: 'failed', reason: '目标文件只读' },
          })
        }
      >
        report-fail
      </button>
      <button
        type="button"
        onClick={() =>
          feedback.report({
            kind: 'mcp',
            workerId: 'env-1',
            workerName: 'core-api',
            operationId: 'op-unk-1',
            label: 'MCP 配置',
            outcome: { status: 'unknown', reason: '等待确认' },
            onReread,
          })
        }
      >
        report-unknown
      </button>
      <button
        type="button"
        onClick={() => {
          for (let i = 1; i <= 4; i += 1) {
            feedback.report({
              kind: 'mcp',
              workerId: 'env-1',
              workerName: 'core-api',
              operationId: `op-batch-${i}`,
              outcome: { status: 'failed', reason: `失败 ${i}` },
            });
          }
        }}
      >
        report-four
      </button>
      <button type="button" onClick={() => toast.success('普通保存成功')}>
        show-toast
      </button>
    </div>
  );
}

it('stacks at most 3 toasts, auto-hides succeeded toast while retaining Activity Center history, and supports clearFinished & Escape', async () => {
  vi.useFakeTimers();
  const rereadSpy = vi.fn();
  const app = await mountRoute(<ActivityDriver onReread={rereadSpy} />, {
    withActivity: true,
    withToast: true,
  });
  cleanup = app.unmount;

  await clickElement(findButton('report-ok', app.host));
  expect(app.host.querySelectorAll('.assembly-toast')).toHaveLength(1);
  expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('已完成 1');

  // After 3.5s, succeeded toast hides while Activity Center keeps the entry
  await act(async () => {
    vi.advanceTimersByTime(3600);
  });
  expect(app.host.querySelectorAll('.assembly-toast')).toHaveLength(0);
  expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('已完成 1');

  // Add fail + unknown + 4 batch failures -> visible toasts capped at 3
  await clickElement(findButton('report-fail', app.host));
  await clickElement(findButton('report-unknown', app.host));
  await clickElement(findButton('report-four', app.host));
  expect(app.host.querySelectorAll('.assembly-toast')).toHaveLength(3);

  // Open Activity Center panel -> toasts hide and all 7 entries render
  await clickElement(app.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  expect(app.host.querySelectorAll('.assembly-toast')).toHaveLength(0);
  expect(app.host.querySelectorAll('.activity-item')).toHaveLength(7);

  // Clicking reread triggers caller callback
  await clickElement(findButton('回读操作状态', app.host));
  expect(rereadSpy).toHaveBeenCalledTimes(1);

  // Escape closes Activity Center panel
  await act(async () => {
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
  });
  expect(app.host.querySelector('.activity-panel')).toBeNull();

  // Reopen and clearFinished removes completed/failed entries while leaving pending reread entry
  await clickElement(app.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  await clickElement(findButton('清空已结束', app.host));
  expect(app.host.querySelectorAll('.activity-item')).toHaveLength(1);
});

it('persists finished entries in sessionStorage across reloads and clears on logout', async () => {
  const storageKey = 'ap-activity:user-1:owned';
  const app1 = await mountRoute(<ActivityDriver />, {
    withActivity: true,
    activityStorageKey: storageKey,
  });
  await clickElement(findButton('report-fail', app1.host));
  expect(window.sessionStorage.getItem(storageKey)).toContain('op-fail-1');
  await app1.unmount();

  // Remount with same storageKey: finished entry stays in Activity Center without re-popping toast
  const app2 = await mountRoute(<ActivityDriver />, {
    withActivity: true,
    activityStorageKey: storageKey,
  });
  cleanup = app2.unmount;
  expect(app2.host.querySelectorAll('.assembly-toast')).toHaveLength(0);
  expect(app2.host.querySelector('.activity-trigger')?.textContent).toContain('失败 1');

  await clickElement(app2.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  expect(app2.host.querySelector('.activity-panel')?.textContent).toContain('目标文件只读');

  clearStoredActivity();
  expect(window.sessionStorage.getItem(storageKey)).toBeNull();
});

it('returns null from useOptionalAssemblyFeedback outside provider and cleans up ToastProvider timers on unmount', async () => {
  vi.useFakeTimers();
  let observed: unknown = 'unset';
  function Probe() {
    observed = useOptionalAssemblyFeedback();
    const toast = useToast();
    return (
      <button type="button" onClick={() => toast.info('即将卸载')}>
        fire
      </button>
    );
  }
  const app = await mountRoute(<Probe />, { withToast: true });
  expect(observed).toBeNull();
  await clickElement(findButton('fire', app.host));
  expect(app.host.querySelector('.toast')?.textContent).toContain('即将卸载');

  await app.unmount();
  // Advancing timers after unmount must not throw or leave active handles
  await act(async () => {
    vi.advanceTimersByTime(10_000);
  });
  expect(vi.getTimerCount()).toBe(0);
});

it('requires confirmation before uninstalling plugins or untrusting hooks and routes results into Activity Center', async () => {
  const posts: { path: string; body: unknown }[] = [];
  const inventory = {
    busy: false,
    hookDiscovery: 'ok',
    plugins: [{ id: 'pr-guard', name: 'PR Guard', version: '0.9.1', enabled: true }],
    hooks: [
      {
        key: 'hook-pr-guard',
        pluginId: 'pr-guard',
        eventName: 'PreToolUse',
        command: 'node scripts/guard.mjs',
        sourcePath: '.codex/plugins/pr-guard/hooks.json',
        trustStatus: 'trusted',
        enabled: true,
        currentHash: 'sha256:9f8e7d6c',
      },
    ],
  };
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (init?.method === 'POST') {
        posts.push({ path, body: init.body ? JSON.parse(String(init.body)) : null });
        return Response.json({ status: 'completed', native: 'succeeded', persistence: 'succeeded', effect: 'new-session' });
      }
      return Response.json(inventory);
    }),
  );

  const app = await mountRoute(<PluginPanel id="env-1" workerName="core-api" running agents={['codex']} />, {
    withActivity: true,
    withToast: true,
  });
  cleanup = app.unmount;

  await vi.waitFor(() => {
    expect(findButton('卸载', app.host).disabled).toBe(false);
  });

  // 1. Row uninstall opens ConfirmDialog without posting until confirmed
  await clickElement(findButton('卸载', app.host));
  expect(posts).toHaveLength(0);
  expect(document.querySelector('[role="dialog"]')?.textContent).toContain('卸载插件「PR Guard」');
  await clickElement(findButton('确认卸载', document.body));

  await vi.waitFor(() => {
    expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('已完成 1');
  });
  expect(posts).toHaveLength(1);
  expect(posts[0]).toEqual({
    path: '/v1/containers/env-1/plugins/codex',
    body: { action: 'uninstall', target: 'pr-guard', confirmed: true },
  });
  expect(app.host.querySelector('.assembly-toast')?.textContent).toContain('卸载 Codex 插件「PR Guard」');
  expect(app.host.querySelectorAll('.toast')).toHaveLength(0);
  expect(app.host.querySelector('section.card [role="status"]')).toBeNull();

  // 2. Maintenance dialog uninstall requires in-place confirmation (single dialog, zero POST before confirm)
  await clickElement(findButton('管理', app.host));
  const maintDialog = document.querySelector('[role="dialog"]')!;
  await clickElement(findButton('卸载', maintDialog));
  expect(posts).toHaveLength(1);
  expect(document.querySelectorAll('[role="dialog"]')).toHaveLength(1);
  expect(maintDialog.textContent).toContain('确认卸载 Codex 插件「PR Guard」');
  await clickElement(findButton('确认卸载', maintDialog));
  await vi.waitFor(() => {
    expect(posts).toHaveLength(2);
  });
  await clickElement(findButton('关闭', maintDialog));

  // 3. Hook inspector untrust requires in-place confirmation (single dialog, zero POST before confirm)
  await clickElement(findButton('查看', app.host));
  const hookDialog = document.querySelector('[role="dialog"]')!;
  await clickElement(findButton('撤销信任', hookDialog));
  expect(posts).toHaveLength(2);
  expect(document.querySelectorAll('[role="dialog"]')).toHaveLength(1);
  await clickElement(findButton('确认撤销信任', hookDialog));
  await vi.waitFor(() => {
    expect(posts).toHaveLength(3);
  });
  expect(posts[2]).toEqual({
    path: '/v1/containers/env-1/plugins/codex',
    body: { action: 'untrust', key: 'hook-pr-guard', currentHash: 'sha256:9f8e7d6c', confirmed: true },
  });
});

it('hides dead reread actions for restored caller-managed unknown entries and keeps 3.5s auto-dismiss stable across parent rerenders', async () => {
  vi.useFakeTimers();
  const storageKey = 'ap-activity:user-1:owned';

  // Seed a caller-managed unknown entry in sessionStorage (simulating reload after unmount)
  window.sessionStorage.setItem(
    storageKey,
    JSON.stringify([
      {
        kind: 'mcp',
        workerId: 'env-1',
        workerName: 'core-api',
        operationId: 'op-restored-unk',
        label: 'MCP 配置',
        scope: 'owned',
        startedAt: Date.now(),
        managedByCaller: true,
        outcome: { status: 'unknown', reason: '刷新前提交结果未知' },
        toastDismissed: true,
      },
    ]),
  );

  const app = await mountRoute(<ActivityDriver />, {
    withActivity: true,
    withToast: true,
    activityStorageKey: storageKey,
  });
  cleanup = app.unmount;

  // Open Activity Center: restored caller-managed unknown entry must NOT render dead reread button
  await clickElement(app.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  expect(app.host.querySelector('.activity-panel')?.textContent).toContain('刷新前提交结果未知');
  expect(
    [...app.host.querySelectorAll('button')].some((btn) => btn.textContent?.trim() === '回读操作状态'),
  ).toBe(false);

  // Close Activity Center, report a succeeded toast, and trigger a parent rerender mid-timer
  await clickElement(app.host.querySelector<HTMLButtonElement>('[aria-label="关闭活动面板"]')!);
  await clickElement(findButton('report-ok', app.host));
  expect(app.host.querySelectorAll('.assembly-toast')).toHaveLength(1);

  await act(async () => {
    vi.advanceTimersByTime(2000);
  });
  // Trigger a rerender of AssemblyFeedback by adding another entry
  await clickElement(findButton('report-fail', app.host));
  expect(app.host.querySelectorAll('.assembly-toast')).toHaveLength(2);

  // Advancing 1600ms (total 3600ms since report-ok) should dismiss report-ok without timer reset
  await act(async () => {
    vi.advanceTimersByTime(1600);
  });
  const remaining = [...app.host.querySelectorAll('.assembly-toast')].map((el) => el.textContent);
  expect(remaining).toHaveLength(1);
  expect(remaining[0]).toContain('清除 OMP 用户指令');
});

it('clears stale onReread callback when subsequent report omits it', async () => {
  function StaleCallbackDriver() {
    const feedback = useAssemblyFeedback();
    return (
      <div>
        <button
          type="button"
          onClick={() =>
            feedback.report({
              kind: 'plugins',
              workerId: 'env-1',
              workerName: 'core-api',
              operationId: 'op-stale-cb',
              outcome: { status: 'unknown', reason: '初次未知' },
              onReread: () => undefined,
            })
          }
        >
          report-with-cb
        </button>
        <button
          type="button"
          onClick={() =>
            feedback.report({
              kind: 'plugins',
              workerId: 'env-1',
              workerName: 'core-api',
              operationId: 'op-stale-cb',
              outcome: { status: 'unknown', reason: '无回调更新' },
            })
          }
        >
          report-without-cb
        </button>
      </div>
    );
  }

  const app = await mountRoute(<StaleCallbackDriver />, { withActivity: true, withToast: true });
  cleanup = app.unmount;

  await clickElement(findButton('report-with-cb', app.host));
  expect([...app.host.querySelectorAll('button')].some((btn) => btn.textContent?.trim() === '回读状态')).toBe(true);
  await clickElement(findButton('report-without-cb', app.host));
  expect([...app.host.querySelectorAll('button')].some((btn) => btn.textContent?.trim() === '回读状态')).toBe(false);
});

it('F3: displays amber partial status for Instructions reload partial without auto-dismiss or skills copy', async () => {
  vi.useFakeTimers();
  const client = createTestQueryClient();
  client.setQueryData(['instructions'], {
    items: [{ id: 'ins-1', name: '代码规范', agent: 'codex', revision: 1, content: '# rules' }],
  });
  client.setQueryData(['worker-instructions', 'env-1'], { items: [] });

  let posted = false;
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/containers/env-1/instructions/preview' && init?.method === 'POST') {
        return Response.json({ agent: 'codex', clear: false, reload: true, path: '/root/.codex/AGENTS.md', confirmation: 'tok' });
      }
      if (path === '/v1/containers/env-1/instructions' && init?.method === 'POST') {
        posted = true;
        return Response.json({ id: 'op-ins-partial', status: 'accepted', reload: true }, { status: 202 });
      }
      if (path === '/v1/containers/env-1/instructions') {
        return Response.json({
          items: posted
            ? [{ id: 'op-ins-partial', status: 'partial', file: 'succeeded', reload: true, reloadStatus: 'partial' }]
            : [],
        });
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const app = await mountRoute(
    <InstructionsPanel id="env-1" workerName="core-api" running agents={['codex']} />,
    { client, withActivity: true, withToast: true },
  );
  cleanup = app.unmount;

  await clickElement(app.host.querySelector<HTMLButtonElement>('[aria-label="用户指令配置"]')!);
  const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((el) =>
    el.textContent?.includes('代码规范'),
  )!;
  await clickElement(option);
  await clickElement(findButton('注入', app.host));

  await act(async () => {
    await vi.advanceTimersByTimeAsync(100);
  });

  const toast = app.host.querySelector('.assembly-toast');
  expect(toast?.className).toContain('is-warn');
  expect(toast?.textContent).toContain('部分结果待核实');
  expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('待确认 1');

  // Partial warning toast must NOT auto-dismiss after 4s
  await act(async () => {
    await vi.advanceTimersByTimeAsync(4000);
  });
  expect(app.host.querySelectorAll('.assembly-toast')).toHaveLength(1);

  // Opening Activity Center must not show Skills-only copy ('目录写入结果未知')
  await clickElement(app.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  const panelText = app.host.querySelector('.activity-panel')?.textContent ?? '';
  expect(panelText).toContain('部分结果待核实');
  expect(panelText).not.toContain('目录写入结果未知');
});

function PendingProbe({ workerId, kind }: { workerId: string; kind: 'mcp' | 'instructions' }) {
  const feedback = useAssemblyFeedback();
  return <span data-testid="pending-flag">{String(feedback.pending(workerId, kind))}</span>;
}

it('F4: tracks ApplyMCPDialog in background after dialog closes and clears pending on completion', async () => {
  const mcpClient = createTestQueryClient();
  mcpClient.setQueryData(['session'], { id: 'u1', admin: false });
  mcpClient.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  mcpClient.setQueryData(['mcp-sources'], {
    items: [{ id: 'mcp-1', name: 'Code Search', revision: 1, enabled: true, transport: 'http', url: 'https://mcp.example' }],
  });
  mcpClient.setQueryData(['containers', 'injection-targets'], [
    { id: 'env-1', name: 'core-api', status: 'running', agents: ['codex'] },
  ]);

  const mcpPoll = Promise.withResolvers<Response>();
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/containers/env-1/mcp/preview' && init?.method === 'POST') {
        return Response.json({ confirmation: 'mcp-tok' });
      }
      if (path === '/v1/containers/env-1/mcp' && init?.method === 'POST') {
        return Response.json(
          {
            id: 'op-mcp-bg',
            status: 'accepted',
            agents: ['codex'],
            reload: true,
            delivery: {},
            connection: 'unknown',
            registration: 'unknown',
            adoption: 'unknown',
          },
          { status: 202 },
        );
      }
      if (path === '/v1/containers/env-1/mcp') {
        return mcpPoll.promise;
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const app = await mountRoute(
    <>
      <PendingProbe workerId="env-1" kind="mcp" />
      <MCP />
    </>,
    { client: mcpClient, withActivity: true, withToast: true },
  );
  cleanup = app.unmount;

  await clickElement(findButton('应用', app.host));
  await clickElement(document.querySelector<HTMLButtonElement>('[aria-label="MCP 应用目标环境"]')!);
  const envOpt = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find(
    (el) => el.textContent?.trim() === 'core-api',
  )!;
  await clickElement(envOpt);
  await clickElement(findButton('确认应用', document));

  await vi.waitFor(() => {
    expect(app.host.querySelector('[data-testid="pending-flag"]')?.textContent).toBe('true');
    expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('处理中 1');
  });

  // Close the dialog while operation is still accepted
  await clickElement(findButton('关闭', document));
  expect(document.querySelector('[role="dialog"]')).toBeNull();

  // Resolve background poll -> Activity Center completes and pending() clears
  await act(async () => {
    mcpPoll.resolve(Response.json({ operation: { id: 'op-mcp-bg', status: 'completed' } }));
  });
  await vi.waitFor(() => {
    expect(app.host.querySelector('[data-testid="pending-flag"]')?.textContent).toBe('false');
    expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('已完成 1');
  });
  expect(app.host.querySelector('.assembly-toast')?.textContent).toContain('MCP 工具配置已同步并生效');
});

it('F4: tracks ApplyPublic in background after dialog closes and clears pending on completion', async () => {
  const pubClient = createTestQueryClient();
  pubClient.setQueryData(['session'], { id: 'u1', admin: false });
  pubClient.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  pubClient.setQueryData(['containers', 'injection-targets'], [
    { id: 'env-1', name: 'core-api', status: 'running', agents: ['codex'] },
  ]);
  const pubSummary = {
    id: 'pub-mcp-1',
    resourceId: 'res-mcp-1',
    kind: 'mcp' as const,
    name: 'Shared Search',
    authorId: 'a1',
    author: 'Alice',
    version: 1,
    sourceId: 's1',
    sourceRevision: 1,
    publishedAt: '2026-12-01T00:00:00Z',
    withdrawn: false,
    current: true,
    transport: 'http' as const,
    enabled: true,
  };
  const pubPoll = Promise.withResolvers<Response>();
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/public-resources') return Response.json({ items: [pubSummary] });
      if (path === '/v1/public-resources/pub-mcp-1') {
        return Response.json({
          ...pubSummary,
          mcp: { id: 'pub-mcp-1', name: 'Shared Search', revision: 1, enabled: true, transport: 'http', url: 'https://shared.example' },
        });
      }
      if (path === '/v1/containers/env-1/public-resources/pub-mcp-1/preview' && init?.method === 'POST') {
        return Response.json({ confirmation: 'pub-tok' });
      }
      if (path === '/v1/containers/env-1/public-resources/pub-mcp-1/apply' && init?.method === 'POST') {
        return Response.json({ id: 'op-pub-mcp', status: 'accepted' }, { status: 202 });
      }
      if (path === '/v1/containers/env-1/mcp') {
        return pubPoll.promise;
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const pubApp = await mountRoute(
    <>
      <PendingProbe workerId="env-1" kind="mcp" />
      <ResourceWorkspace kind="mcp" actions={null}>
        {null}
      </ResourceWorkspace>
    </>,
    {
      client: pubClient,
      initialEntries: ['/?view=shared&version=pub-mcp-1&action=apply'],
      withActivity: true,
      withToast: true,
    },
  );
  cleanup = pubApp.unmount;

  await vi.waitFor(() => {
    expect(document.querySelector<HTMLButtonElement>('[aria-label="公共资源目标环境"]')?.disabled).toBe(false);
  });
  await clickElement(document.querySelector<HTMLButtonElement>('[aria-label="公共资源目标环境"]')!);
  const pubEnvOpt = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find(
    (el) => el.textContent?.trim() === 'core-api',
  )!;
  await clickElement(pubEnvOpt);
  await clickElement(findButton('确认应用', document));

  await vi.waitFor(() => {
    expect(pubApp.host.querySelector('[data-testid="pending-flag"]')?.textContent).toBe('true');
    expect(pubApp.host.querySelector('.activity-trigger')?.textContent).toContain('处理中 1');
  });

  // Close public apply dialog
  await clickElement(document.querySelector<HTMLButtonElement>('[aria-label="关闭"]')!);
  expect(document.querySelector('[role="dialog"]')).toBeNull();

  await act(async () => {
    pubPoll.resolve(Response.json({ operation: { id: 'op-pub-mcp', status: 'completed' } }));
  });
  await vi.waitFor(() => {
    expect(pubApp.host.querySelector('[data-testid="pending-flag"]')?.textContent).toBe('false');
    expect(pubApp.host.querySelector('.activity-trigger')?.textContent).toContain('已完成 1');
  });
});

it('F5: preserves server error message on InstructionsPanel 503 and closes Instructions inject dialog with workerName on 202', async () => {
  // Part 1: 503 error message must not be overwritten by generic fallback
  const client1 = createTestQueryClient();
  client1.setQueryData(['instructions'], {
    items: [{ id: 'ins-1', name: '代码规范', agent: 'codex', revision: 1, content: '# rules' }],
  });
  client1.setQueryData(['worker-instructions', 'env-1'], { items: [] });

  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/containers/env-1/instructions/preview' && init?.method === 'POST') {
        return Response.json({ agent: 'codex', clear: false, reload: true, path: '/root/.codex/AGENTS.md', confirmation: 'tok' });
      }
      if (path === '/v1/containers/env-1/instructions' && init?.method === 'POST') {
        return Response.json({ error: { code: 'WORKER_UNREACHABLE', message: 'Worker 通道暂不可达' } }, { status: 503 });
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const app1 = await mountRoute(
    <InstructionsPanel id="env-1" workerName="core-api" running agents={['codex']} />,
    { client: client1, withActivity: true, withToast: true },
  );
  cleanup = app1.unmount;

  await clickElement(app1.host.querySelector<HTMLButtonElement>('[aria-label="用户指令配置"]')!);
  const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((el) =>
    el.textContent?.includes('代码规范'),
  )!;
  await clickElement(option);
  await clickElement(findButton('注入', app1.host));

  await vi.waitFor(() => {
    expect(app1.host.querySelector('.assembly-toast')?.textContent).toContain('Worker 通道暂不可达');
  });
  expect(app1.host.querySelector('.assembly-toast')?.textContent).not.toContain('请回读核实，再决定是否重新应用');
  await clickElement(app1.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  expect(app1.host.querySelector('.activity-panel')?.textContent).toContain('Worker 通道暂不可达');
  await app1.unmount();
  cleanup = null;

  // Part 2: Injecting from Instructions page closes dialog on 202 and displays real workerName
  const client2 = createTestQueryClient();
  client2.setQueryData(['session'], { id: 'u1', admin: false });
  client2.setQueryData(['instructions'], {
    items: [{ id: 'ins-1', name: '代码规范', agent: 'codex', revision: 1, content: '# rules' }],
  });
  client2.setQueryData(['containers', 'injection-targets'], [
    { id: 'env-1', name: 'core-api', status: 'running', agents: ['codex'] },
  ]);

  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/containers/env-1/instructions/preview' && init?.method === 'POST') {
        return Response.json({ agent: 'codex', clear: false, reload: true, path: '/root/.codex/AGENTS.md', confirmation: 'tok' });
      }
      if (path === '/v1/containers/env-1/instructions' && init?.method === 'POST') {
        return Response.json({ id: 'op-ins-dlg', status: 'accepted', reload: true }, { status: 202 });
      }
      if (path === '/v1/containers/env-1/instructions') {
        return Response.json({ items: [{ id: 'op-ins-dlg', status: 'accepted', reload: true }] });
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const app2 = await mountRoute(<Instructions />, {
    client: client2,
    withActivity: true,
    withToast: true,
  });
  cleanup = app2.unmount;

  await clickElement(findButton('注入', app2.host));
  expect(document.querySelector('[role="dialog"]')).not.toBeNull();
  await clickElement(document.querySelector<HTMLButtonElement>('[aria-label="选择目标环境"]')!);
  const envOption = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find(
    (el) => el.textContent?.trim() === 'core-api',
  )!;
  await clickElement(envOption);
  const dialog = document.querySelector('[role="dialog"]')!;
  await clickElement(findButton('注入', dialog));

  await vi.waitFor(() => {
    expect(document.querySelector('[role="dialog"]')).toBeNull();
  });
  expect(app2.host.querySelector('.assembly-toast')?.textContent).toContain('core-api · Codex 用户指令：处理中');
  expect(app2.host.querySelector('.assembly-toast')?.textContent).not.toContain('env-1');
});

it('F6: avoids double polling on /instructions and /mcp when Activity Center Watch is tracking', async () => {
  vi.useFakeTimers();

  // 1) InstructionsPanel single-poller verification
  let insPolls = 0;
  let insAccepted = false;
  const insClient = createTestQueryClient();
  insClient.setQueryData(['instructions'], {
    items: [{ id: 'ins-1', name: '代码规范', agent: 'codex', revision: 1, content: '# rules' }],
  });
  insClient.setQueryData(['worker-instructions', 'env-1'], { items: [] });

  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/containers/env-1/instructions/preview' && init?.method === 'POST') {
        return Response.json({ agent: 'codex', clear: false, reload: true, path: '/root/.codex/AGENTS.md', confirmation: 'tok' });
      }
      if (path === '/v1/containers/env-1/instructions' && init?.method === 'POST') {
        insAccepted = true;
        return Response.json({ id: 'op-ins-poll', status: 'accepted', reload: true }, { status: 202 });
      }
      if (path === '/v1/containers/env-1/instructions') {
        insPolls += 1;
        return Response.json({
          items: insAccepted ? [{ id: 'op-ins-poll', status: 'accepted', reload: true }] : [],
        });
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const insApp = await mountRoute(
    <InstructionsPanel id="env-1" workerName="core-api" running agents={['codex']} />,
    { client: insClient, withActivity: true, withToast: true },
  );
  cleanup = insApp.unmount;

  await clickElement(insApp.host.querySelector<HTMLButtonElement>('[aria-label="用户指令配置"]')!);
  const insOpt = [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((el) =>
    el.textContent?.includes('代码规范'),
  )!;
  await clickElement(insOpt);
  await clickElement(findButton('注入', insApp.host));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(50);
  });

  // Reset count after initial submit & Watch boot fetch; advance 3s -> only Watch polls (1/sec = 3)
  insPolls = 0;
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1000);
    await vi.advanceTimersByTimeAsync(1000);
    await vi.advanceTimersByTimeAsync(1000);
  });
  expect(insPolls).toBe(3);

  await insApp.unmount();
  cleanup = null;

  // 2) MCPPanel single-poller verification
  let mcpPolls = 0;
  let mcpAccepted = false;
  const mcpClient = createTestQueryClient();
  const source = { id: 'mcp-1', name: 'Code Search', revision: 1, enabled: true, transport: 'http', url: 'https://mcp.example' };
  mcpClient.setQueryData(['mcp-sources'], { items: [source] });
  mcpClient.setQueryData(['worker-mcp', 'env-1'], {
    snapshot: { agents: { codex: [] } },
    operation: { id: 'old', status: 'completed', agents: ['codex'], reload: true, delivery: {}, connection: 'unknown', registration: 'unknown', adoption: 'unknown' },
  });
  mcpClient.setQueryData(['worker-mcp-native', 'env-1'], {
    busy: false,
    agents: { codex: { status: 'current', entries: [] } },
  });

  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/containers/env-1/mcp/preview' && init?.method === 'POST') {
        return Response.json({ confirmation: 'mcp-tok' });
      }
      if (path === '/v1/containers/env-1/mcp' && init?.method === 'POST') {
        mcpAccepted = true;
        return Response.json(
          {
            id: 'op-mcp-poll',
            status: 'accepted',
            agents: ['codex'],
            reload: true,
            delivery: {},
            connection: 'unknown',
            registration: 'unknown',
            adoption: 'unknown',
          },
          { status: 202 },
        );
      }
      if (path === '/v1/containers/env-1/mcp') {
        mcpPolls += 1;
        return Response.json({
          snapshot: { agents: { codex: [] } },
          operation: mcpAccepted
            ? { id: 'op-mcp-poll', status: 'accepted', agents: ['codex'], reload: true, delivery: {}, connection: 'unknown', registration: 'unknown', adoption: 'unknown' }
            : { id: 'old', status: 'completed', agents: ['codex'], reload: true, delivery: {}, connection: 'unknown', registration: 'unknown', adoption: 'unknown' },
        });
      }
      if (path === '/v1/containers/env-1/mcp/native') {
        return Response.json({ busy: false, agents: { codex: { status: 'current', entries: [] } } });
      }
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }),
  );

  const mcpApp = await mountRoute(
    <MCPPanel id="env-1" workerName="core-api" running agents={['codex']} />,
    { client: mcpClient, withActivity: true, withToast: true },
  );
  cleanup = mcpApp.unmount;

  await clickElement(mcpApp.host.querySelector<HTMLButtonElement>('[aria-label="选择 MCP"] [aria-label="Code Search"]')!);
  await clickElement(findButton('应用 MCP', mcpApp.host));
  await act(async () => {
    await vi.advanceTimersByTimeAsync(50);
  });

  // Reset count after initial submit & Watch boot fetch; advance 4s -> only Watch polls (1/sec = 4, NOT 6)
  mcpPolls = 0;
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1000);
    await vi.advanceTimersByTimeAsync(1000);
    await vi.advanceTimersByTimeAsync(1000);
    await vi.advanceTimersByTimeAsync(1000);
  });
  expect(mcpPolls).toBe(4);
});
