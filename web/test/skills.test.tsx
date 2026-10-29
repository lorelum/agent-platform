// @vitest-environment jsdom
import { setTimeout as delay } from 'node:timers/promises';
import { act } from 'react';
import type { ComponentProps, ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { expect, it, vi } from 'vitest';
import type * as UI from '../src/ui';
import Skills from '../src/pages/Skills';
import SkillDetail from '../src/pages/SkillDetail';
import { MemoryRouter, Routes, Route } from 'react-router-dom';

function SkillRoutes() {
  return <MemoryRouter initialEntries={['/skills']}><Routes><Route path="/skills" element={<Skills />} /><Route path="/skills/:id" element={<SkillDetail />} /></Routes></MemoryRouter>;
}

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
    const button = [...host.querySelectorAll<HTMLElement>('button, a')].find((item) => item.textContent?.trim() === text);
    if (!button) throw new Error(`Missing button ${text}`);
    await act(async () => { button.click(); await delay(0); });
  };
  try {
    await act(async () => root.render(<QueryClientProvider client={client}><SkillRoutes /></QueryClientProvider>));
    expect(host.querySelector('h1')?.textContent).toBe('Skill');
    expect(host.querySelector('.config-tab[aria-current="page"]')?.textContent).toBe('skill template');
    expect(host.textContent).not.toContain('平台当前内容，不是实时绑定');
    await click('skill 列表');
    expect(host.textContent).toContain('导入 skill');
    await click('skill template');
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

async function mountSkills(items: unknown[] = [], templates: unknown[] = []) {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['skills'], { items });
  client.setQueryData(['skill-templates'], { items: templates });
  const host = document.createElement('div');
  document.body.append(host);
  const root = createRoot(host);
  await act(async () => root.render(<QueryClientProvider client={client}><SkillRoutes /></QueryClientProvider>));
  const click = async (name: string) => {
    const button = [...host.querySelectorAll<HTMLElement>('button, a')].find((item) => item.textContent?.trim() === name);
    if (!button) throw new Error(`Missing button ${name}`);
    await act(async () => { button.click(); await delay(0); });
  };
  await click('skill 列表');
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
    await view.click('导入 skill');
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

it('imports selected GitHub skills using the resolved commit and requires confirmation for existing content updates', async () => {
  const requests: Array<{ path: string; body: unknown }> = [];
  const skill = { id: 'existing', name: 'review', directory: 'review', revision: 2, source: { kind: 'github' } };
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (!init?.method) return Response.json({ items: [skill] });
    requests.push({ path, body: JSON.parse(String(init.body)) });
    return Response.json(path.endsWith('/preview') ? { candidates, source: { kind: 'github', repository: 'team/skills', commit: 'a'.repeat(40) } } : { items: [] });
  }));
  const view = await mountSkills([skill]);
  try {
    await view.click('导入 skill'); await view.click('GitHub');
    const repository = view.host.querySelector<HTMLInputElement>('input[placeholder="https://github.com/owner/repository"]')!;
    await act(async () => { Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(repository, 'https://github.com/team/skills'); repository.dispatchEvent(new Event('input', { bubbles: true })); });
    await view.click('识别 skill');
    await act(async () => {
      view.host.querySelector<HTMLInputElement>('input[aria-label="选择 writing"]')!.click();
      view.host.querySelector<HTMLInputElement>('input[aria-label="选择 testing"]')!.click();
      const target = view.host.querySelector<HTMLSelectElement>('select[aria-label="导入目标 review"]')!;
      target.value = 'existing'; target.dispatchEvent(new Event('change', { bubbles: true }));
    });
    await view.click('添加所选 (1)');
    expect(requests).toHaveLength(1);
    expect(view.host.querySelector('[aria-label="更新 Skill"]')).not.toBeNull();
    await view.click('确认更新');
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
    expect(view.host.querySelector('[title]')).toBeNull();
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
    expect(view.host.querySelector('.config-tab[aria-current="page"]')?.textContent).toBe('skill 列表');
  } finally { await view.close(); }
});

it('shows at most four template badges and keeps all members in the editor', async () => {
  const items = Array.from({ length: 8 }, (_, index) => ({ id: `skill-${index}`, name: `skill-${index}`, source: { kind: 'upload' } }));
  const view = await mountSkills(items, [{ id: 'all', name: '工程开发', revision: 1, members: items.map((item) => item.id) }]);
  try {
    await view.click('skill template');
    expect([...view.host.querySelectorAll('.skill-members .skill-tag')].map((item) => item.textContent)).toEqual(['skill-0', 'skill-1', 'skill-2', 'skill-3']);
    expect(view.host.querySelector('.config-name .resource-meta')).toBeNull();
    expect(view.host.querySelector('.skill-members button')).toBeNull();
    await view.click('工程开发');
    const dialog = view.host.querySelector('[aria-label="编辑模板"]');
    expect(dialog?.querySelectorAll('input[type="checkbox"]')).toHaveLength(8);
    expect(dialog?.textContent).toContain('skill-7');
  } finally { await view.close(); }
});
