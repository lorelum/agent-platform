// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act } from 'react';
import type { ReactNode } from 'react';
import type * as UI from '../src/shared/ui';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import { RuntimeCombinationCard } from '../src/features/environments/RuntimeCombinationCard';

vi.mock('../src/shared/ui', async (importOriginal) => ({
  ...await importOriginal<typeof UI>(),
  Dialog: ({ title, children, onDismiss }: { title: string; children: ReactNode; onDismiss: () => void }) =>
    <section role="dialog" aria-label={title}>{children}<button onClick={onDismiss}>关闭更新对话框</button></section>,
}));

it('retries an accepted runtime update with the original key and request after losing its response', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  const target = { base: { repository: 'base', tag: 'baseline-v2.10' }, agents: { codex: { repository: 'codex', tag: 'baseline-v2.10' } } };
  let version = 7;
  let containerReads = 0;
  let updates = 0;
  let checks = 0;
  const requests: Array<{ key: string | null; body: string }> = [];
  let accepted: { key: string | null; body: string } | undefined;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers/example') {
      containerReads++;
      return Response.json({ id: 'example', version });
    }
    if (path === '/v1/containers/example/runtime-update-status') return Response.json({ revision: version, state: 'released', pods: [], readyPods: 0, desiredReplicas: 0, templateMatches: true, runtimeMatches: false });
    if (path === '/v1/containers/example/runtime-update-check') {
      checks++;
      return Response.json({ revision: version, status: 'available', maintenanceRequired: false, target, release: { tag: 'baseline-v2.10', url: 'https://example.test/release', combination: target } });
    }
    if (path === '/v1/containers/example/runtime-update' && init?.method === 'POST') {
      const request = { key: new Headers(init.headers).get('Idempotency-Key'), body: String(init.body) };
      requests.push(request);
      if (!accepted) {
        accepted = request;
        updates++;
        version++;
        throw new TypeError('accepted, but response lost');
      }
      if (request.key === accepted.key && request.body === accepted.body) return Response.json({ version });
      // An advanced revision can be a second update, not a replay.
      if (JSON.parse(request.body).revision === version) { updates++; version++; }
      return Response.json({ version });
    }
    throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
  }));
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  const click = async (label: string) => {
    const button = [...host.querySelectorAll('button')].find((item) => item.textContent?.trim() === label);
    if (!button) throw new Error(`Button not found: ${label}`);
    await act(async () => {
      button.click();
      await delay(0);
    });
  };
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RuntimeCombinationCard detail={{ id: 'example', version: 7, resident: { complete: true, combination: { ...target, base: { repository: 'base', tag: 'baseline-v2.9' } } } }} /></QueryClientProvider>));
    expect(checks).toBe(0);
    await click('检查更新');
    await click('更新到最新成功发布');
    const confirmation = host.querySelector<HTMLInputElement>('[role="dialog"] input[type="checkbox"]');
    if (!confirmation) throw new Error('Update confirmation not found');
    await act(async () => confirmation.click());
    await click('确认更新');
    expect(version).toBe(8);
    await click('关闭更新对话框');
    await click('重试原更新');
    const retryConfirmation = host.querySelector<HTMLInputElement>('[role="dialog"] input[type="checkbox"]');
    if (!retryConfirmation) throw new Error('Retry confirmation not found');
    await act(async () => retryConfirmation.click());
    await click('确认更新');
    expect(requests).toEqual([accepted, accepted]);
    expect(JSON.parse(requests[1].body)).toEqual({ revision: 7, maintenance: false, target });
    expect(containerReads).toBe(0);
    expect(checks).toBe(1);
    expect(updates).toBe(1);
    expect(host.querySelector('[role="dialog"]')).toBeNull();
  } finally {
    await act(async () => root.unmount());
    client.clear();
    host.remove();
    vi.unstubAllGlobals();
  }
});
