// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act } from 'react';
import type { ComponentProps, ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import type * as UI from '../src/ui';
import Skills from '../src/pages/Skills';

vi.mock('../src/ui', async (original) => ({
  ...await original<typeof UI>(),
  Dialog: ({ title, children }: { title: string; children: ReactNode }) => <section role="dialog" aria-label={title}>{children}</section>,
  SelectMenu: ({ value, onChange, options, ariaLabel, placeholder }: ComponentProps<typeof UI.SelectMenu>) =>
    <select aria-label={ariaLabel} value={value} onChange={(event) => onChange(event.target.value)}><option value="">{placeholder}</option>{options.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}</select>,
}));

it('opens templates first and injects the selected template into a running environment after confirmation', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['skills'], { items: [{ id: 'review', name: '代码审查', directory: 'review', source: { kind: 'upload' } }] });
  client.setQueryData(['skill-templates'], { items: [{ id: 'daily', name: '日常开发', revision: 1, members: ['review'] }] });
  const requests: Array<{ path: string; body: unknown }> = [];
  let applied = false;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers') return Response.json({ items: [{ id: 'worker', name: '开发环境', status: 'running' }, { id: 'released', name: '已释放环境', status: 'released' }] });
    if (path === '/v1/containers/worker/skills' && !init?.method) return Response.json({ directories: applied ? ['review'] : [], operation: applied ? { id: 'op', status: 'completed', items: [], reload: false } : undefined });
    if (init?.method === 'POST') {
      const body: unknown = JSON.parse(String(init.body));
      requests.push({ path, body });
      if (path.endsWith('/preview')) return Response.json({ replace: ['review'], remove: ['old'], reload: true, confirmation: 'confirmed-scope', snapshot: { digest: 'digest' } });
      if (path === '/v1/containers/worker/skills') { applied = true; return Response.json({ id: 'op', status: 'accepted' }, { status: 202 }); }
    }
    throw new Error(`Unexpected request: ${path}`);
  }));
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  const click = async (text: string) => {
    const button = [...host.querySelectorAll('button')].find((item) => item.textContent?.trim() === text);
    if (!button) throw new Error(`Missing button ${text}`);
    await act(async () => { button.click(); await delay(0); });
  };
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><Skills /></QueryClientProvider>));
    expect(host.querySelector('h1')?.textContent).toBe('Skill');
    expect(host.querySelector('.config-tab[aria-current="page"]')?.textContent).toBe('Skill Template');
    expect(host.textContent).not.toContain('平台当前内容，不是实时绑定');
    await click('Skill 列表');
    expect(host.textContent).toContain('导入 Skill');
    await click('Skill Template');
    await click('注入');
    await act(async () => { await delay(0); });
    const select = host.querySelector<HTMLSelectElement>('select[aria-label="选择目标环境"]');
    if (!select) throw new Error('Missing environment picker');
    expect([...select.options].map((item) => item.value)).toEqual(['', 'worker']);
    await act(async () => { select.value = 'worker'; select.dispatchEvent(new Event('change', { bubbles: true })); await delay(0); });
    const reload = host.querySelector<HTMLInputElement>('input[type="checkbox"]');
    if (!reload) throw new Error('Missing reload control');
    expect(host.querySelector('[aria-label="注入模板 · 日常开发"]')?.textContent).not.toContain('更新运行组合');
    await act(async () => reload.click());
    await click('预览注入');
    expect(requests).toEqual([{ path: '/v1/containers/worker/skills/preview', body: { templateId: 'daily', reload: true } }]);
    expect(host.querySelector('[aria-label="确认注入"]')?.textContent).toContain('本地修改');
    expect(host.textContent).toContain('未归档主会话');
    await click('确认注入');
    expect(requests[1]).toEqual({ path: '/v1/containers/worker/skills', body: { templateId: 'daily', reload: true, confirmation: 'confirmed-scope' } });
    expect(applied).toBe(true);
    expect(host.querySelector('[aria-label="确认注入"]')).toBeNull();
  } finally {
    await act(async () => root.unmount());
    client.clear(); host.remove(); vi.unstubAllGlobals();
  }
});
