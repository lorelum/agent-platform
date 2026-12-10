// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { expect, it, vi } from 'vitest';
import RunHistory from '../src/features/custom-agents/RunHistory';
import type { Schemas } from '../src/api/client';

it('opens a direct Run URL, pages historical results and finds another Run by its full ID', async () => {
  const newer = '00000000-0000-0000-0000-000000000001';
  const older = '00000000-0000-0000-0000-000000000002';
  const current = { runId: newer, conversationId: 'conversation', workerId: 'deleted-worker', definitionId: 'removed-profile',
    profileId: 'removed-profile', source: 'trigger', triggerKind: 'schedule', status: 'succeeded', acceptedAt: '2026-12-10T10:00:00Z',
    dispatchAt: '2026-12-10T10:00:01Z' } satisfies Schemas['AgentRunSummary'];
  const previous = { ...current, runId: older, source: 'continuation' } satisfies Schemas['AgentRunSummary'];
  const artifact = { artifactId: 'original', name: 'report.md', size: 8, sha256: 'digest' };
  const fetcher = vi.fn(async (url: string) => {
    if (url === `/v1/agent-runs?workerId=${current.workerId}`) return Response.json({ items: [current], nextCursor: newer });
    if (url === `/v1/agent-runs?workerId=${current.workerId}&cursor=${newer}`) return Response.json({ items: [previous] });
    if (url === `/v1/agent-runs/${newer}`) return Response.json({ ...current, report: '自动执行报告', mode: 'unattended', artifacts: [] });
    if (url === `/v1/agent-runs/${older}`) return Response.json({ ...previous, report: '续聊报告', mode: 'interactive', artifacts: [artifact] });
    if (url === `/v1/agent-runs/${older}/artifacts/original`) return new Response('# report');
    throw new Error(`Unexpected request ${url}`);
  });
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  vi.stubGlobal('fetch', fetcher);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const workerPath = `/environments/${current.workerId}`;
  const router = createMemoryRouter([{ path: '/environments/:id', element: <RunHistory workerId={current.workerId} /> }], { initialEntries: [`${workerPath}?tab=runs&runId=${newer}`] });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  async function visible(text: string) {
    await vi.waitFor(async () => {
      await act(async () => { await delay(0); });
      expect(host.textContent).toContain(text);
    });
  }
  async function clickLink(label: string) {
    const link = Array.from(host.querySelectorAll('a')).find(node => node.textContent === label);
    if (!link) throw new Error(`Missing link ${label}`);
    await act(async () => link.click());
  }
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    await visible('自动执行报告');
    expect(fetcher.mock.calls.map(([url]) => url)).toEqual([`/v1/agent-runs/${newer}`]);
    expect(host.textContent).toContain(current.workerId);
    expect(host.textContent).toContain(current.profileId);
    expect(Array.from(host.querySelectorAll('time'), time => time.dateTime)).toEqual([current.acceptedAt, current.dispatchAt]);

    await clickLink('返回运行历史');
    await visible('定时');
    await clickLink('更早记录');
    await visible('会话');
    await clickLink(older);
    await visible('续聊报告');
    expect(router.state.location.pathname).toBe(workerPath);
    expect(router.state.location.search).toBe(`?tab=runs&cursor=${newer}&runId=${older}`);
    await clickLink('返回运行历史');
    await visible('会话');
    const input = host.querySelector('input')!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(input, ` ${older} `);
      input.dispatchEvent(new Event('input', { bubbles: true }));
    });
    const submit = host.querySelector<HTMLButtonElement>('button[type="submit"]')!;
    expect(submit.disabled).toBe(false);
    await act(async () => submit.click());
    await visible('续聊报告');
    expect(router.state.location.search).toBe(`?tab=runs&cursor=${newer}&runId=${older}`);

    const create = vi.fn((_blob: Blob) => 'blob:run-history');
    vi.stubGlobal('URL', class extends URL { static createObjectURL = create; static revokeObjectURL = vi.fn(); });
    const download = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      expect(this.download).toBe(artifact.name);
      expect(this.href).toBe('blob:run-history');
    });
    await act(async () => host.querySelector<HTMLButtonElement>('[aria-label="下载 report.md"]')!.click());
    await visible('已开始下载 report.md');
    expect(download).toHaveBeenCalledOnce();
    expect(await create.mock.calls[0][0].text()).toBe('# report');
  } finally {
    await act(async () => root.unmount());
    client.clear();
    router.dispose();
    host.remove();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  }
});
