// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act, useEffect, useState } from 'react';
import type { ComponentProps, ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider, useQueryClient } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import type * as OverlayMod from '@/components/Overlay';
import type * as SelectMenuMod from '@/components/SelectMenu';
import { AssemblyFeedback } from '@/app/AssemblyFeedback';
import Skills from '@/features/resources/skills/Skills';
import SkillDetail from '@/features/resources/skills/SkillDetail';
import { SkillsPanel } from '@/features/resources/skills/SkillsPanel';
import { InstructionsPanel } from '@/features/resources/instructions/InstructionsPanel';
import { createMemoryRouter, Outlet, RouterProvider } from 'react-router-dom';

function SkillRoutes({ tab }: { tab: 'templates' | 'content' }) {
  const client = useQueryClient();
  const [router] = useState(() => createMemoryRouter([
    {
      element: <AssemblyFeedback scope="owned" pageClient={client}><Outlet /></AssemblyFeedback>,
      children: [{ path: '/skills', element: <Skills /> }, { path: '/skills/:id', element: <SkillDetail /> }],
    },
  ], { initialEntries: [`/skills?tab=${tab}`] }));
  useEffect(() => () => router.dispose(), [router]);
  return <RouterProvider router={router} />;
}

vi.mock('@/components/Overlay', async (original) => ({
  ...await original<typeof OverlayMod>(),
  Dialog: ({ title, children }: { title: string; children: ReactNode }) => <section role="dialog" aria-label={title}>{children}</section>,
}));
vi.mock('@/components/SelectMenu', async (original) => ({
  ...await original<typeof SelectMenuMod>(),
  SelectMenu: ({ value, onChange, options, ariaLabel, placeholder }: ComponentProps<typeof SelectMenuMod.SelectMenu>) =>
    <select aria-label={ariaLabel} value={value} onChange={(event) => onChange(event.target.value)}><option value="">{placeholder}</option>{options.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}</select>,
}));

it('injects a Skill template in one confirmation and displays refresh evidence separately', async () => {
  const requests: Array<{ path: string; body: unknown }> = [];
  const { promise: operationResponse, resolve: finishOperation } = Promise.withResolvers<Response>();
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers?page_size=100') return Response.json({ items: [{ id: 'worker', name: '开发环境', status: 'running' }, { id: 'released', name: '已释放环境', status: 'released' }] });
    if (path === '/v1/containers/worker/skills' && !init?.method) return operationResponse;
    if (init?.method === 'POST') {
      const body: unknown = JSON.parse(String(init.body));
      requests.push({ path, body });
      if (path.endsWith('/preview')) return Response.json({ confirmation: 'confirmed-scope', replace: ['review'], reload: true });
      if (path === '/v1/containers/worker/skills') return Response.json({ id: 'op', status: 'accepted' }, { status: 202 });
    }
    throw new Error(`Unexpected request: ${path}`);
  }));
  const view = await mountSkills(
    [{ id: 'review', name: '代码审查', directory: 'review', source: { kind: 'upload' } }],
    [{ id: 'daily', name: '日常开发', revision: 1, members: ['review'] }],
    'templates',
  );
  const { host, click } = view;
  try {
    await click('注入');
    await act(async () => { await delay(0); });
    const select = host.querySelector<HTMLSelectElement>('select[aria-label="选择目标环境"]');
    if (!select) throw new Error('Missing environment picker');
    expect([...select.options].map((item) => item.value)).toEqual(['', 'worker']);
    await act(async () => { select.value = 'worker'; select.dispatchEvent(new Event('change', { bubbles: true })); await delay(0); });
    expect(host.querySelector('[aria-label="应用方式"]')).toBeNull();
    expect(requests).toEqual([]);
    const submitBtn = [...host.querySelectorAll<HTMLButtonElement>('[role="dialog"] button')].find((b) => b.textContent?.trim() === '注入')!;
    await act(async () => { submitBtn.click(); await delay(0); });
    expect(requests).toEqual([
      { path: '/v1/containers/worker/skills/preview', body: { templateId: 'daily', reload: true } },
      { path: '/v1/containers/worker/skills', body: { templateId: 'daily', reload: true, confirmation: 'confirmed-scope' } },
    ]);
    expect(host.querySelector('[role="dialog"]')).toBeNull();
    expect(host.querySelector('.assembly-notices [role="status"]')?.textContent).toContain('开发环境 · Skill 模板：处理中');
    await act(async () => finishOperation(Response.json({ operation: { id: 'op', status: 'partial', reload: true, reloadStatus: 'partial', items: [{ directory: 'review', status: 'succeeded' }] } })));
    await vi.waitFor(async () => {
      await act(async () => { await delay(0); });
      const notice = host.querySelector('.assembly-notices [role="alert"]');
      expect(notice?.textContent).toContain('部分结果待核实');
      expect(notice?.querySelector('a')?.getAttribute('href')).toBe('/environments/worker?tab=resources');
      expect(host.querySelector('.activity-panel')).toBeNull();
    });
    await click('查看详情');
    const panel = host.querySelector('.activity-panel');
    expect(panel?.textContent).toContain('review');
    expect(panel?.textContent).toContain('目录已写入');
  } finally { await view.close(); }
});

async function mountSkills(items: unknown[] = [], templates: unknown[] = [], tab: 'templates' | 'content' = 'content') {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['skills'], { items });
  client.setQueryData(['skill-templates'], { items: templates });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  await act(async () => root.render(<QueryClientProvider client={client}><SkillRoutes tab={tab} /></QueryClientProvider>));
  const click = async (name: string) => {
    const button = [...host.querySelectorAll<HTMLElement>('button, a')].find((item) => item.textContent?.trim() === name);
    if (!button) throw new Error(`Missing button ${name}`);
    await act(async () => { button.click(); await delay(0); });
    return button;
  };
  return { host, click, async close() { await act(async () => root.unmount()); client.clear(); host.remove(); vi.unstubAllGlobals(); } };
}

const candidates = ['review', 'writing', 'testing'].map((name) => ({ path: `repository/${name}`, name, digest: name, files: 2, bytes: 100 }));

it('scans a local directory, excludes unrelated files, and supports individual and all remaining imports without editable names', async () => {
  const requests: Array<{ path: string; body: unknown }> = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (!init?.method) return Response.json({ items: [] });
    requests.push({ path, body: JSON.parse(String(init.body)) });
    return Response.json(path.endsWith('/preview') ? { candidates, source: { kind: 'upload' } } : { items: [] });
  }));
  const view = await mountSkills();
  try {
    await view.click('导入 Skill');
    expect(view.host.textContent).not.toContain('ZIP');
    expect(view.host.textContent).not.toContain('自动识别目录');
    const picker = view.host.querySelector<HTMLInputElement>('input[type="file"]')!;
    expect(picker.hasAttribute('webkitdirectory')).toBe(true);
    const paths = ['repository/review/SKILL.md', 'repository/review/references/help.txt', 'repository/writing/SKILL.md', 'repository/testing/SKILL.md', 'repository/README.md'];
    const files = paths.map((path) => {
      const file = new File(['test'], path.split('/').at(-1)!);
      Object.defineProperties(file, { webkitRelativePath: { value: path }, arrayBuffer: { value: async () => new TextEncoder().encode('test').buffer } });
      return file;
    });
    await act(async () => { Object.defineProperty(picker, 'files', { value: files }); picker.dispatchEvent(new Event('change', { bubbles: true })); await delay(0); });
    expect(requests[0]).toMatchObject({ path: '/v1/skill-imports/preview', body: { files: paths.slice(0, 4).map((path) => ({ path, mode: 420, data: 'dGVzdA==' })) } });
    expect(view.host.querySelector('input[aria-label="名称"]')).toBeNull();
    expect(view.host.textContent).not.toContain('安装目录');
    await view.click('添加');
    expect(requests[1]).toMatchObject({ body: { selections: [{ path: 'repository/review', name: 'review', directory: 'review', digest: 'review' }] } });
    expect(view.host.querySelectorAll('.skill-added')).toHaveLength(1);
    await view.click('全部添加');
    expect(requests[2]).toMatchObject({ body: { selections: candidates.slice(1).map((item) => ({ path: item.path, name: item.name, directory: item.name, digest: item.digest })) } });
    expect(view.host.querySelectorAll('.skill-added')).toHaveLength(3);
  } finally { await view.close(); }
});

it('imports selected GitHub skills using the resolved commit and overwrites an existing skill in a single click inside the dialog', async () => {
  const requests: Array<{ path: string; body: unknown }> = [];
  const skill = { id: 'existing', name: 'review', directory: 'review', revision: 2, source: { kind: 'github' } };
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (!init?.method) return Response.json({ items: [skill] });
    requests.push({ path, body: JSON.parse(String(init.body)) });
    return Response.json(path.endsWith('/preview') ? { candidates, source: { kind: 'github', repository: 'team/skills', commit: 'a'.repeat(40) } } : { items: [] });
  }));
  const view = await mountSkills([skill]);
  try {
    await view.click('导入 Skill'); await view.click('GitHub');
    const repository = view.host.querySelector<HTMLInputElement>('input[placeholder="https://github.com/owner/repository"]')!;
    await act(async () => { Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(repository, 'https://github.com/team/skills'); repository.dispatchEvent(new Event('input', { bubbles: true })); });
    await view.click('识别 skill');
    await act(async () => {
      view.host.querySelector<HTMLInputElement>('input[aria-label="选择 writing"]')!.click();
      view.host.querySelector<HTMLInputElement>('input[aria-label="选择 testing"]')!.click();
      const target = view.host.querySelector<HTMLSelectElement>('select[aria-label="导入目标 review"]')!;
      target.value = 'existing'; target.dispatchEvent(new Event('change', { bubbles: true }));
    });
    const updateButton = await view.click('更新 1 项');
    expect(updateButton.className).toContain('btn-primary');
    expect(requests).toHaveLength(2);
    expect(requests[1]).toMatchObject({ body: { repository: 'team/skills', ref: 'a'.repeat(40), selections: [{ path: 'repository/review', name: 'review', directory: 'review', id: 'existing', revision: 2 }] } });
  } finally { await view.close(); }
});

it('shows source icons and reads SKILL.md, reference files, and binary notices without rendering executable HTML', async () => {
  const skill = { id: 'review', name: 'review', directory: 'review', source: { kind: 'github', repository: 'team/skills' } };
  const encode = (text: string) => btoa(String.fromCharCode(...new TextEncoder().encode(text)));
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ skill, files: [
    { path: 'SKILL.md', mode: 420, data: encode('# 审查指南\n<script>bad()</script>') },
    { path: 'references/help.txt', mode: 420, data: encode('辅助文件正文') },
    { path: 'image.bin', mode: 420, data: 'AP8=' },
  ] })));
  const view = await mountSkills([skill]);
  try {
    expect(view.host.textContent).not.toContain('安装目录');
    expect(view.host.textContent).not.toContain('重命名');
    expect(view.host.querySelector('[role="img"][aria-label="GitHub"]')).not.toBeNull();
    expect(view.host.querySelector('.skill-source a')?.getAttribute('href')).toBe('https://github.com/team/skills');
    expect(view.host.querySelector('.skill-actions')?.textContent).toBe('删除');
    await view.click('review');
    await act(async () => { await delay(10); });
    expect(view.host.querySelector('[role="dialog"]')).toBeNull();
    expect(view.host.querySelector('.skill-file-sidebar-head')?.textContent).toBe('文件');
    expect(view.host.querySelector('.skill-file-tree > li button')?.textContent).toBe('SKILL.md');
    expect(view.host.querySelector('.skill-file-text')?.textContent).toContain('# 审查指南');
    expect(view.host.querySelector('.skill-file-text')?.textContent).toContain('<script>bad()</script>');
    expect(view.host.querySelector('script')).toBeNull();
    await view.click('help.txt');
    expect(view.host.querySelector('.skill-file-text')?.textContent).toBe('辅助文件正文');
    await view.click('image.bin');
    expect(view.host.querySelector('.skill-binary-notice')?.textContent).toContain('二进制文件');
    await view.click('返回');
    expect(view.host.querySelector('a[href="/skills/review"]')?.textContent).toBe('review');
  } finally { await view.close(); }
});


it('selects all skills from a partial template selection and clears the complete selection', async () => {
  const view = await mountSkills([
    { id: 'skill-alpha', name: 'Alpha', source: { kind: 'upload' } },
    { id: 'skill-beta', name: 'Beta', source: { kind: 'upload' } },
  ], [], 'templates');
  try {
    await view.click('新建模板');
    const checkboxes = [...view.host.querySelectorAll<HTMLInputElement>('.skill-choice input[type="checkbox"]')];
    const selectAll = view.host.querySelector<HTMLInputElement>('input[aria-label="全选 Skill"]');
    if (!selectAll) throw new Error('Missing select-all checkbox');
    await act(async () => { checkboxes[0].click(); });
    expect(checkboxes.map((input) => input.checked)).toEqual([true, false]);
    expect(selectAll.indeterminate).toBe(true);
    await act(async () => { selectAll.click(); });
    expect(checkboxes.map((input) => input.checked)).toEqual([true, true]);
    expect(selectAll.indeterminate).toBe(false);
    await act(async () => { selectAll.click(); });
    expect(checkboxes.map((input) => input.checked)).toEqual([false, false]);
  } finally { await view.close(); }
});

it('does not submit after an instruction snapshot fails or replay a lost clear response', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['resident-agents'], [
    { id: 'codex', displayName: 'Codex', capabilities: { instructions: true, mcp: true, plugins: true } },
    { id: 'omp', displayName: 'OMP', capabilities: { instructions: true, mcp: true, plugins: true } },
  ]);
  client.setQueryData(['instructions'], { items: [{ id: 'omp-config', name: 'OMP 用户指令', agent: 'omp' }] });
  client.setQueryData(['worker-instructions', 'worker'], { items: [{ agent: 'omp', instruction: { configId: 'omp-config', name: 'OMP 用户指令', status: 'succeeded' } }] });
  const requests: Array<{ path: string; body: unknown }> = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (init?.method === 'POST') {
      const body = JSON.parse(String(init.body));
      requests.push({ path, body });
      if (path.endsWith('/preview') && !body.clear) return new Response('snapshot unavailable', { status: 503 });
      if (path.endsWith('/preview')) return Response.json({
        agent: 'omp', clear: true, reload: true,
        path: '/root/.omp/agent/AGENTS.md', confirmation: 'clear-preview',
      });
      throw new TypeError('apply accepted, response lost');
    }
    throw new Error(`Unexpected request: ${path}`);
  }));
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  const click = async (name: string) => {
    const button = [...host.querySelectorAll('button')].find((element) => element.textContent?.trim() === name);
    if (!button) throw new Error(`Missing button ${name}`);
    await act(async () => { button.click(); await delay(0); });
    return button;
  };
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><InstructionsPanel id="worker" running agents={['codex', 'omp']} /></QueryClientProvider>));
    const select = host.querySelector<HTMLSelectElement>('select[aria-label="用户指令配置"]');
    if (!select) throw new Error('Missing instruction picker');
    await act(async () => { select.value = 'omp-config'; select.dispatchEvent(new Event('change', { bubbles: true })); await delay(0); });
    expect(host.querySelector('[aria-label="应用方式"]')).toBeNull();
    await click('注入');
    expect(requests).toEqual([
      { path: '/v1/containers/worker/instructions/preview', body: { agent: 'omp', configId: 'omp-config', clear: false, reload: true } },
    ]);
    await click('清除 omp');
    expect(host.querySelector('[role="dialog"]')).toBeNull();
    expect(requests).toEqual([
      { path: '/v1/containers/worker/instructions/preview', body: { agent: 'omp', configId: 'omp-config', clear: false, reload: true } },
      { path: '/v1/containers/worker/instructions/preview', body: { agent: 'omp', clear: true, reload: true } },
      { path: '/v1/containers/worker/instructions', body: { agent: 'omp', clear: true, reload: true, confirmation: 'clear-preview' } },
    ]);
    const clear = await click('清除 omp');
    expect(clear).toHaveProperty('disabled', true);
    expect(requests).toHaveLength(3);
  } finally {
    await act(async () => root.unmount());
    client.clear(); host.remove(); vi.unstubAllGlobals();
  }
});

it('unblocks SkillsPanel after an uncertain apply once inventory reread succeeds', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['skill-templates'], { items: [{ id: 'daily', name: '日常开发', revision: 1, members: ['review'] }] });
  let inventoryReads = 0;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/v1/containers/worker/skills/inventory') {
      inventoryReads += 1;
      if (inventoryReads === 1) return Response.json({ items: [] });
      if (inventoryReads === 2) return new Response('temporary failure', { status: 503 });
      return Response.json({ items: ['review'] });
    }
    if (init?.method === 'POST' && path === '/v1/containers/worker/skills/preview') {
      return Response.json({ confirmation: 'confirmed', replace: ['review'], reload: true });
    }
    if (init?.method === 'POST' && path === '/v1/containers/worker/skills') {
      throw new TypeError('network lost after submit');
    }
    throw new Error(`Unexpected request: ${path}`);
  }));
  const router = createMemoryRouter([
    {
      path: '/',
      element: (
        <AssemblyFeedback scope="owned" pageClient={client}>
          <SkillsPanel id="worker" workerName="开发环境" running />
        </AssemblyFeedback>
      ),
    },
  ]);
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  const findButton = (name: string) => {
    const button = [...host.querySelectorAll<HTMLButtonElement>('button')].find((el) => el.textContent?.trim() === name);
    if (!button) throw new Error(`Missing button ${name}`);
    return button;
  };
  const click = async (name: string) => {
    const button = findButton(name);
    await act(async () => { button.click(); await delay(10); });
    return button;
  };
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    await act(async () => { await delay(10); });
    const select = host.querySelector<HTMLSelectElement>('select[aria-label="skill 模板"]')!;
    await act(async () => { select.value = 'daily'; select.dispatchEvent(new Event('change', { bubbles: true })); await delay(0); });
    await click('注入');
    expect(host.textContent).toContain('提交结果无法确认');
    expect(findButton('注入').disabled).toBe(true);
    // First reread fails: stays uncertain and blocked
    await click('回读 Skill 清单');
    expect(findButton('注入').disabled).toBe(true);
    // Second reread succeeds: clears uncertain and error, unblocking panel
    await click('回读 Skill 清单');
    expect(findButton('注入').disabled).toBe(false);
    expect(host.textContent).not.toContain('提交结果无法确认');
    expect([...host.querySelectorAll('button')].some((el) => el.textContent?.trim() === '回读 Skill 清单')).toBe(false);
    expect(host.textContent).toContain('review');
  } finally {
    await act(async () => root.unmount());
    router.dispose();
    client.clear();
    host.remove();
    vi.unstubAllGlobals();
  }
});

it('does not fetch private skills or templates when opened directly on ?view=shared', async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const paths: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    paths.push(path);
    if (path === '/v1/public-resources?kind=skill') return Response.json({ items: [] });
    if (path === '/v1/auth/session') return Response.json({ id: 'user', admin: false });
    throw new Error(`Unexpected request: ${path}`);
  }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const router = createMemoryRouter([{ path: '/skills', element: <Skills /> }], { initialEntries: ['/skills?view=shared'] });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>));
    await act(async () => { await delay(15); });
    expect(paths).not.toContain('/v1/skills');
    expect(paths).not.toContain('/v1/skill-templates');
  } finally {
    await act(async () => root.unmount());
    router.dispose();
    client.clear();
    host.remove();
    vi.unstubAllGlobals();
  }
});

it('requires confirming in ConfirmDialog before deleting a Skill or Skill template', async () => {
  const deleted: string[] = [];
  const stubFetch = () =>
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (init?.method === 'DELETE') {
        deleted.push(path);
        return new Response(null, { status: 204 });
      }
      if (path === '/v1/skills' || path === '/v1/skill-templates') return Response.json({ items: [] });
      if (path === '/v1/public-resources?kind=skill') return Response.json({ items: [] });
      if (path === '/v1/auth/session') return Response.json({ id: 'user', admin: false });
      throw new Error(`Unexpected request: ${init?.method ?? 'GET'} ${path}`);
    }));
  const clickInDoc = async (label: string) => {
    const btn = [...document.querySelectorAll<HTMLButtonElement>('button')].find((el) => el.textContent?.trim() === label);
    if (!btn) throw new Error(`Missing button ${label}`);
    await act(async () => { btn.click(); await delay(0); });
  };

  // Delete template requires ConfirmDialog
  stubFetch();
  const tplView = await mountSkills(
    [{ id: 'review', name: '代码审查', directory: 'review', source: { kind: 'upload' } }],
    [{ id: 'daily', name: '日常开发', revision: 1, members: ['review'] }],
    'templates',
  );
  try {
    await tplView.click('删除');
    expect(deleted).toEqual([]);
    expect(document.body.textContent).toContain('删除模板「日常开发」？');
    await clickInDoc('取消');
    expect(deleted).toEqual([]);
    await tplView.click('删除');
    await clickInDoc('确认删除');
    expect(deleted).toEqual(['/v1/skill-templates/daily']);
  } finally { await tplView.close(); }

  // Delete skill requires ConfirmDialog
  deleted.length = 0;
  stubFetch();
  const skillView = await mountSkills(
    [{ id: 'review', name: '代码审查', directory: 'review', source: { kind: 'upload' } }],
    [],
    'content',
  );
  try {
    await skillView.click('删除');
    expect(deleted).toEqual([]);
    expect(document.body.textContent).toContain('删除 Skill「代码审查」？');
    await clickInDoc('确认删除');
    expect(deleted).toEqual(['/v1/skills/review']);
  } finally { await skillView.close(); }
});

it('does not render a broken 应用 button in Skills empty-state SharedRecommendations', async () => {
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === '/v1/public-resources?kind=skill') {
      return Response.json({
        items: [{
          id: 'pub-skill-1',
          resourceId: 'res-skill-1',
          kind: 'skill',
          name: '团队代码审查',
          authorId: 'author-1',
          author: 'Alice',
          version: 1,
          sourceId: 'src-1',
          sourceRevision: 1,
          publishedAt: '2026-12-01T00:00:00Z',
          withdrawn: false,
          current: true,
        }],
      });
    }
    if (path === '/v1/auth/session') return Response.json({ id: 'user', admin: false });
    throw new Error(`Unexpected request: ${path}`);
  }));
  const view = await mountSkills([], [], 'content');
  try {
    await vi.waitFor(async () => {
      await act(async () => { await delay(10); });
      expect(view.host.querySelector('[aria-label="团队共享推荐"]')).not.toBeNull();
    });
    const section = view.host.querySelector('[aria-label="团队共享推荐"]')!;
    const labels = [...section.querySelectorAll('button')].map((b) => b.textContent?.trim());
    expect(labels).toContain('复制');
    expect(labels).toContain('查看');
    expect(labels).not.toContain('应用');
  } finally { await view.close(); }
});
