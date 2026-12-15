// @vitest-environment jsdom
import { act, useState } from 'react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { clearStoredActivity, useAssemblyFeedback, useOptionalAssemblyFeedback } from '@/app/AssemblyFeedback';
import { useToast } from '@/components/Feedback';
import { PluginPanel } from '@/features/resources/plugins/PluginPanel';
import { clickElement, findButton, mountRoute } from './harness';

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

it('routes PluginPanel operations into Activity Center without inline result banners or duplicate toasts', async () => {
  const inventory = {
    busy: false,
    hookDiscovery: 'ok',
    plugins: [{ id: 'pr-guard', name: 'PR Guard', version: '0.9.1', enabled: true }],
    hooks: [],
  };
  vi.stubGlobal(
    'fetch',
    vi.fn(async (_path: string, init?: RequestInit) => {
      if (init?.method === 'POST') {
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
  await clickElement(findButton('卸载', app.host));
  await vi.waitFor(() => {
    expect(app.host.querySelector('.activity-trigger')?.textContent).toContain('已完成 1');
  });
  expect(app.host.querySelector('.assembly-toast')?.textContent).toContain('卸载 Codex 插件「PR Guard」');
  expect(app.host.querySelectorAll('.toast')).toHaveLength(0);
  expect(app.host.querySelector('section.card [role="status"]')).toBeNull();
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

it('tracks instructions and mcp operations in background after caller unmounts and clears stale onReread on re-report', async () => {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const path = new URL(typeof input === 'string' ? input : input.toString(), 'http://localhost').pathname;
      if (path === '/v1/containers/env-1/instructions') {
        return Response.json({
          items: [{ id: 'op-ins-bg', status: 'completed', file: 'succeeded', reload: true, reloadStatus: 'reloaded' }],
        });
      }
      if (path === '/v1/containers/env-1/mcp') {
        return Response.json({
          operation: { id: 'op-mcp-bg', status: 'completed' },
        });
      }
      throw new Error(`Unexpected request: ${path}`);
    }),
  );

  function TrackAndUnmount() {
    const feedback = useAssemblyFeedback()!;
    const [mounted, setMounted] = useState(true);
    if (!mounted) return <div data-testid="unmounted" />;
    return (
      <div>
        <button
          type="button"
          onClick={() => {
            feedback.track({ kind: 'instructions', workerId: 'env-1', workerName: 'core-api', operationId: 'op-ins-bg', label: 'Codex 用户指令' });
            feedback.track({ kind: 'mcp', workerId: 'env-1', workerName: 'core-api', operationId: 'op-mcp-bg', label: 'MCP 配置' });
            setMounted(false);
          }}
        >
          start-and-unmount
        </button>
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

  const app = await mountRoute(<TrackAndUnmount />, { withActivity: true, withToast: true });
  cleanup = app.unmount;

  await clickElement(findButton('report-with-cb', app.host));
  await clickElement(findButton('report-without-cb', app.host));
  // Stale onReread must be cleared when subsequent report omits it
  expect([...app.host.querySelectorAll('button')].some((btn) => btn.textContent?.trim() === '回读状态')).toBe(false);

  await clickElement(findButton('start-and-unmount', app.host));
  await vi.waitFor(() => {
    const trigger = app.host.querySelector('.activity-trigger');
    expect(trigger?.textContent).toContain('待确认 1');
  });
  await clickElement(app.host.querySelector<HTMLButtonElement>('.activity-trigger')!);
  const panelText = app.host.querySelector('.activity-panel')?.textContent ?? '';
  expect(panelText).toContain('Codex 用户指令');
  expect(panelText).toContain('托管 MCP 配置已应用');
});
