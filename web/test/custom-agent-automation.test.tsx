// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryRouter, RouterProvider } from 'react-router-dom';
import { afterEach, expect, it, vi } from 'vitest';
import Automation from '../src/features/custom-agents/Automation';
import type { Schemas } from '../src/api/client';

const worker = { workerId: 'ctr-000000000001', workerName: '环境 A', profileId: 'daily', name: '日报助手', source: 'mine', revision: 2 } satisfies Schemas['CustomAgentAssignment'];
const schedule = { id: 'morning', definitionId: 'daily', workerId: worker.workerId, input: '保存日报', cron: '0 9 * * *', timezone: 'Asia/Shanghai', enabled: true, requiresReport: true, nextDue: '2026-12-10T01:00:00Z' } satisfies Schemas['AgentSchedule'];
const cleanup: Array<() => Promise<void>> = [];
afterEach(async () => { for (const fn of cleanup.splice(0)) await fn(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });
async function mount(receipts: Partial<Schemas['AgentTrigger']>[], assigned: boolean, respond?: (url: string) => Response | undefined) {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  let config = schedule;
  let runReads = 0;
  const fetcher = vi.fn(async (url: string, init?: RequestInit) => {
    const custom = respond?.(url);
    if (custom) return custom;
    if (url === '/v1/agent-schedules') return Response.json([config]);
    if (url === '/v1/agent-schedules/morning' && init?.method === 'PUT') {
      const body = JSON.parse(String(init.body));
      if (body.workerId !== config.workerId || body.cron !== config.cron || body.input !== config.input || body.timezone !== config.timezone || body.enabled !== false) return Response.json({}, { status: 422 });
      config = { ...config, ...body, nextDue: undefined };
      return Response.json(config);
    }
    if (url === '/v1/agent-triggers?scheduleId=morning') return Response.json({ triggers: receipts.map(t => ({ recordedAt: '2026-12-09T01:00:00Z', timezone: 'Asia/Shanghai', ...t })) });
    if (url === '/v1/agent-runs/old-run') {
      runReads++;
      return Response.json({ runId: 'old-run', definitionId: 'daily', workerId: worker.workerId, conversationId: 'conversation-1', source: 'trigger',
        mode: 'unattended', status: 'succeeded', revision: 1, contentId: 'sha256:old', artifacts: [], report: '文本已交付', trigger: receipts[0] });
    }
    throw new Error(`Unexpected request ${url}`);
  });
  vi.stubGlobal('fetch', fetcher);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const router = createMemoryRouter([{ path: '/', element: <Automation workers={assigned ? [worker] : []} profileId="daily" /> }]);
  const host = document.createElement('div'); document.body.append(host);
  const root = createRoot(host);
  cleanup.push(async () => { await act(async () => root.unmount()); client.clear(); router.dispose(); host.remove(); });
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
  return { host, runReads: () => runReads };
}
async function visible(host: HTMLElement, text: string) {
  await vi.waitFor(async () => {
    await act(async () => { await delay(0); });
    expect(host.textContent).toContain(text);
  });
}
async function click(text: string, parent: ParentNode = document) {
  const button = Array.from(parent.querySelectorAll('button')).find(b => (b.getAttribute('aria-label') ?? b.textContent?.trim()) === text);
  if (!button) throw new Error(`缺少按钮：${text}`);
  await act(async () => button.click());
}
it('shows the newest non-dispatch instead of presenting an older successful Run, and allows pausing a detached schedule', async () => {
  const { host, runReads } = await mount([{ status: 'not_dispatched', reason: 'profile_not_assigned' }, { runId: 'old-run', status: 'accepted' }], false);
  await visible(host, '未派发：此配置已从 Worker 移除');
  expect(runReads()).toBe(0);
  await click('查看结果', host);
  const history = document.querySelector<HTMLElement>('[role="dialog"]')!;
  await visible(history, '未派发：此配置已从 Worker 移除');
  expect(history.textContent).not.toContain('文本已交付');
  await click('关闭', history);
  const nextDue = new Intl.DateTimeFormat('zh-CN', { timeZone: schedule.timezone, dateStyle: 'medium', timeStyle: 'short' }).format(new Date(schedule.nextDue));
  expect(host.textContent).toContain(nextDue);
  const pause = Array.from(host.querySelectorAll('button')).find(b => b.textContent === '暂停');
  if (!pause) throw new Error('缺少暂停入口');
  await act(async () => pause.click());
  await visible(host, '已暂停');
  expect(host.textContent).not.toContain(nextDue);
});
it('keeps the actual bound revision and missing required original distinct from a successful run', async () => {
  const { host } = await mount([{ status: 'accepted', runId: 'old-run', requiresReport: true }], true);
  await visible(host, '已完成 · 缺少原件');
  const latest = host.querySelector<HTMLElement>('section[aria-label="上次触发"]')!;
  const expectedTime = new Intl.DateTimeFormat('zh-CN', { timeZone: 'Asia/Shanghai', dateStyle: 'medium', timeStyle: 'short' }).format(new Date('2026-12-09T01:00:00Z'));
  expect(latest.querySelector('time')?.textContent).toBe(expectedTime);
  expect(latest.textContent).not.toContain(schedule.input);
  expect(latest.textContent).not.toContain('r1');
  await click('查看结果', host);
  const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
  await visible(dialog, '文本已交付');
  expect(dialog.querySelector('details')?.open).toBe(false);
  expect(dialog.querySelector('details')?.textContent).toContain('配置版本：r1');
  expect(dialog.textContent).not.toContain('sha256:old');
  expect(dialog.textContent).not.toContain('old-run');
  expect(dialog.textContent).toContain('未登记要求的原件');
});

it('opens the clicked schedule even when another Worker has a cached report at the same time', async () => {
  const { host } = await mount([{ status: 'accepted', runId: 'old-run' }], true, url => {
    if (url === '/v1/agent-schedules') return Response.json([schedule, { ...schedule, id: 'other', workerId: 'worker-b' }]);
    if (url === '/v1/agent-triggers?scheduleId=other') return Response.json({ triggers: [] });
  });
  await visible(host, '已完成');
  const other = Array.from(host.querySelectorAll('tbody tr')).find(row => row.textContent?.includes('worker-b'))!;
  await click('查看结果', other);
  await vi.waitFor(async () => {
    await act(async () => { await delay(0); });
    expect(document.querySelector('[role="dialog"]')?.textContent).toContain('暂无触发记录');
  });
  expect(document.querySelector('[role="dialog"]')?.textContent).not.toContain('文本已交付');
});

it('keeps an unknown Run distinct from both a dispatch refusal and a success', async () => {
  const { host } = await mount([{ status: 'accepted', runId: 'uncertain', requiresReport: true }], true, url =>
    url === '/v1/agent-runs/uncertain' ? Response.json({ status: 'unknown', revision: 1, artifacts: [], failure: 'worker_pod_replaced' }) : undefined);
  await visible(host, '结果未知 · 缺少原件');
  await click('查看结果', host);
  const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
  await visible(dialog, '结果未知');
  expect(dialog.querySelector('details:not([open])')?.textContent).toContain('worker_pod_replaced');
  expect(dialog.textContent).not.toContain('未派发');
});

it('opens older event receipts in place, reindexes originals and downloads only the selected Run’s bytes', async () => {
  const artifact = { artifactId: 'report-id', name: 'report.md', size: 9, sha256: 'report-digest' };
  const event = { id: 'delivery', workerId: worker.workerId, definitionId: 'daily', requiresReport: true, enabled: true,
    eventType: 'deployment', inputTemplate: 'report', source: 'git', secretRef: 'rule-secret' };
  const recent = { id: 'new-event', recordedAt: '2026-12-09T12:00:00Z', eventId: 'newest', reason: 'rule_disabled', status: 'not_dispatched' };
  const prior = { id: 'old-event', recordedAt: '2026-12-08T12:00:00Z', ruleId: event.id, eventId: 'previous', runId: 'event-run', requiresReport: true, status: 'accepted' };
  const result = { runId: 'event-run', definitionId: 'daily', workerId: worker.workerId, conversationId: 'event-conversation',
    source: 'trigger', mode: 'unattended', status: 'succeeded', revision: 2, contentId: 'event-digest', report: '部署报告', trigger: prior };
  let indexed = false;
  let downloadStatus = 503;
  const path = '/v1/agent-runs/event-run';
  const { host } = await mount([], true, url => {
    if (url === '/v1/agent-event-rules') return Response.json([event]);
    if (url === '/v1/agent-triggers?ruleId=delivery') return Response.json({ triggers: [recent], nextCursor: 7 });
    if (url === '/v1/agent-triggers?ruleId=delivery&cursor=7') return Response.json({ triggers: [prior] });
    if (url === `${path}?refreshArtifacts=true`) indexed = true;
    if (url === path || url === `${path}?refreshArtifacts=true`) return Response.json({ ...result, artifacts: indexed ? [artifact] : [] });
    if (url === `${path}/artifacts/report-id`) return new Response(downloadStatus === 200 ? '# report\n' : '', { status: downloadStatus });
  });
  await click('事件规则', host);
  await visible(host, '未派发：规则已停用');
  await click('全部触发记录', host);
  const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
  await visible(dialog, '未派发：规则已停用');
  expect(dialog.querySelector('time')?.dateTime).toBe(recent.recordedAt);
  await click('更早记录', dialog);
  await visible(dialog, '已受理');
  expect(dialog.querySelector('time')?.dateTime).toBe(prior.recordedAt);
  expect(dialog.textContent).not.toContain(prior.runId);
  await click('查看结果', dialog);
  await visible(dialog, '部署报告');
  expect(dialog.textContent).toContain('未登记要求的原件');
  const disclosure = dialog.querySelector('details')!;
  expect(disclosure.open).toBe(false);
  await act(async () => disclosure.querySelector('summary')!.click());
  expect(disclosure.open).toBe(true);
  await click('刷新原件索引', dialog);
  await visible(dialog, '已刷新，当前登记原件 1 个');
  expect(dialog.textContent).not.toContain('未登记要求的原件');
  await click('下载 report.md', dialog);
  await visible(dialog, 'Worker 暂离线');
  downloadStatus = 410;
  await click('下载 report.md', dialog);
  await visible(dialog, '原件不可用');
  expect(dialog.textContent).toContain('部署报告');
  downloadStatus = 200;
  const create = vi.fn((_blob: Blob) => 'blob:report-fixture');
  vi.stubGlobal('URL', class extends URL { static createObjectURL = create; static revokeObjectURL = vi.fn(); });
  const download = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
    expect(this.download).toBe('report.md'); expect(this.href).toBe('blob:report-fixture');
  });
  await click('下载 report.md', dialog);
  await visible(dialog, '已开始下载 report.md');
  expect(download).toHaveBeenCalledTimes(1);
  expect(await create.mock.calls[0][0].text()).toBe('# report\n');
  await click('返回触发记录', dialog);
  await visible(dialog, '已完成');
  expect(dialog.querySelector('time')?.dateTime).toBe(prior.recordedAt);
  await click('返回最新记录', dialog);
  await visible(dialog, '未派发：规则已停用');
  expect(dialog.querySelector('time')?.dateTime).toBe(recent.recordedAt);
});
