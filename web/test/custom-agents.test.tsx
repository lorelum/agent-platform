// @vitest-environment jsdom
import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { createMemoryRouter, RouterProvider, type RouterProviderProps } from 'react-router-dom';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setTimeout as delay } from 'node:timers/promises';
import ProfileEditor from '@/features/custom-agents/ProfileEditor';
import Catalog from '@/features/custom-agents/Catalog';
import { WorkerAgents } from '@/features/custom-agents/Assignments';
import RunHistory from '@/features/custom-agents/RunHistory';
import { profileDetail, type Profile } from '@/features/custom-agents/api';

const base = '/v1/custom-agent-profiles';
const initial: Profile = { id: 'summary', name: '摘要助手', source: 'mine', model: 'example/model', systemInstructions: '整理摘要。', revision: 1, workerCount: 0 };
let profile: Profile, host: HTMLDivElement, root: Root, client: QueryClient, router: RouterProviderProps['router'];
let request: (path: string, init?: RequestInit) => Response | undefined;
beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  host = document.createElement('div'); document.body.append(host); root = createRoot(host);
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(['session'], { id: 'owner', username: '用户甲' });
  profile = { ...initial }; request = () => undefined;
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    const result = request(path, init); if (result) return result;
    if (init?.method && init.method !== 'GET') throw Error(`Unexpected ${init.method} ${path}`);
    if (path === `${base}/${profile.id}`) return Response.json(profile);
    if (path === `${base}/${profile.id}/versions`) return Response.json(profile.revision ? [profile] : []);
    if (path === `${base}/${profile.id}/workers` || path === '/v1/agent-schedules' || path === '/v1/agent-event-rules') return Response.json([]);
    if (path === '/v1/custom-agent-runtime/catalog') return Response.json({ capabilities: [] });
    if (path === '/v1/containers?page_size=100') return Response.json({ items: [] });
    throw Error(`Unexpected GET ${path}`);
  }));
});
afterEach(async () => { await act(async () => root.unmount()); router.dispose(); client.clear(); host.remove(); vi.unstubAllGlobals(); });
async function flush() { await act(async () => { await delay(15); }); }
async function mount(path: string) {
  router = createMemoryRouter([
    { path: '/custom-agents/new', element: <ProfileEditor /> }, { path: '/custom-agents/p/:id', element: <ProfileEditor /> },
    { path: '/custom-agents', element: <Catalog /> },
    { path: '/worker', element: <WorkerAgents workerId="A" /> },
    { path: '/runs', element: <RunHistory workerId="A" /> },
  ], { initialEntries: [path] });
  await act(async () => root.render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>)); await flush();
}
function button(name: string, parent: ParentNode = host) {
  const b = [...parent.querySelectorAll('button')].find(el => (el.getAttribute('aria-label') || el.textContent?.trim()) === name);
  if (!b) throw Error(`Missing button: ${name}`); return b;
}
async function click(name: string, parent?: ParentNode) { await act(async () => button(name, parent).click()); await flush(); }
function input(label: string) {
  const field = [...host.querySelectorAll('label')].find(el => el.textContent === label)?.querySelector('input');
  if (!field) throw Error(`Missing field: ${label}`); return field;
}
async function fill(label: string, value: string) {
  const field = [...host.querySelectorAll('label')].find(el => el.textContent === label)?.querySelector('input, textarea');
  if (!(field instanceof HTMLInputElement || field instanceof HTMLTextAreaElement)) throw Error(`Missing field: ${label}`);
  await act(async () => { Object.getOwnPropertyDescriptor(Object.getPrototypeOf(field), 'value')!.set!.call(field, value); field.dispatchEvent(new Event('input', { bubbles: true })); });
}

it('publishes against the revision actually edited and keeps the draft on conflict', async () => {
  profile = { ...profile, runtimeVersion: 'ap-custom/v2', nativeTools: ['read'] };
  let submitted: unknown;
  request = (path, init) => {
    if (path === `${base}/summary/versions` && init?.method === 'POST') {
      submitted = JSON.parse(String(init.body));
      return Response.json({ error: { code: 'CONFLICT', message: '版本已变更' } }, { status: 409 });
    }
  };
  await mount('/custom-agents/p/summary'); await fill('名称', '未发布的草稿');
  profile = { ...profile, revision: 2, name: '他处已发布' };
  await act(async () => { await client.refetchQueries({ queryKey: profileDetail(profile.id).queryKey }); }); await flush();
  await click('发布新版本');
  expect(submitted).toMatchObject({ baseRevision: 1, name: '未发布的草稿' });
  expect(submitted).not.toHaveProperty('nativeTools');
  expect(host.textContent).toContain('版本已变更'); expect(input('名称').value).toBe('未发布的草稿');
  await click('放弃更改'); expect(input('名称').value).toBe('他处已发布');
});

it('can explicitly clear the last selected tool when publishing a revision', async () => {
  profile = { ...profile, runtimeVersion: 'ap-custom/v2', nativeTools: ['read'] };
  let submitted: unknown;
  request = (path, init) => {
    if (path === '/v1/custom-agent-runtime/catalog') return Response.json({ capabilities: [
      { kind: 'nativeTool', name: 'read', version: 'ap-custom/v2', status: 'declared' },
    ] });
    if (path === `${base}/summary/versions` && init?.method === 'POST') {
      submitted = JSON.parse(String(init.body));
      profile = { ...profile, revision: 2, nativeTools: [] };
      return Response.json(profile, { status: 201 });
    }
  };
  await mount('/custom-agents/p/summary');
  await click('选择能力');
  const option = () => document.querySelector<HTMLButtonElement>('.cap-option')!;
  await vi.waitFor(() => expect(option()?.getAttribute('aria-pressed')).toBe('true'));
  await act(async () => option().click()); await click('应用选择', document);
  await click('发布新版本');
  expect(submitted).toMatchObject({ baseRevision: 1, nativeTools: [] });
});

it('can explicitly remove retired capabilities not present in the current catalog and publish save_result', async () => {
  profile = {
    ...profile,
    runtimeVersion: 'ap-custom/v2',
    nativeTools: ['read'],
    tools: ['save_report'],
    toolPolicies: { save_report: 'allow' },
    skills: { 'daily-report': '' },
    mcpTools: [{ sourceId: 'retired-src', toolName: 'lookup', policy: 'ask' }],
  };
  let submitted: unknown;
  request = (path, init) => {
    if (path === '/v1/custom-agent-runtime/catalog') return Response.json({ capabilities: [
      { kind: 'nativeTool', name: 'read', version: 'ap-custom/v2', status: 'declared' },
      { kind: 'tool', name: 'save_result', version: 'save_result/v1', policy: 'allow', status: 'declared' },
    ] });
    if (path === `${base}/summary/versions` && init?.method === 'POST') {
      submitted = JSON.parse(String(init.body));
      profile = { ...profile, revision: 2, tools: ['save_result'], toolPolicies: { save_result: 'allow' }, skills: {}, mcpTools: [] };
      return Response.json(profile, { status: 201 });
    }
  };
  await mount('/custom-agents/p/summary');
  await click('移除 save_report');
  await click('移除 daily-report');
  await click('移除 retired-src / lookup');
  await click('选择能力');
  await click('自定义工具', document);
  const option = () => [...document.querySelectorAll<HTMLButtonElement>('.cap-option')].find(el => el.querySelector('strong')?.textContent === 'save_result')!;
  await vi.waitFor(() => expect(option()).toBeDefined());
  await act(async () => option().click());
  await click('应用选择', document);
  await click('发布新版本');
  expect(submitted).toMatchObject({
    baseRevision: 1,
    nativeTools: ['read'],
    tools: ['save_result'],
    toolPolicies: { save_result: 'allow' },
    skills: {},
    mcpTools: [],
  });
});

it('publishes independent policies for same-name MCP tools and keeps the native selection', async () => {
  const mcpTools = ['first', 'second'].map(sourceId => ({ sourceId, toolName: 'lookup', policy: 'ask' as const }));
  profile = { ...profile, nativeTools: ['read'], tools: ['save_result'], toolPolicies: { save_result: 'allow' }, mcpTools };
  let submitted: unknown;
  request = (path, init) => {
    if (path === `${base}/summary/versions` && init?.method === 'POST') {
      submitted = JSON.parse(String(init.body));
      return Response.json({ ...profile, revision: 2 }, { status: 201 });
    }
  };
  await mount('/custom-agents/p/summary');
  async function choose(subject: string, value: string) {
    await click(`${subject} 执行策略`);
    const popup = document.getElementById(button(`${subject} 执行策略`).getAttribute('aria-controls')!)!;
    const option = [...popup.querySelectorAll<HTMLElement>('[role="option"]')].find(el => el.textContent === value);
    expect(option).toBeDefined();
    await act(async () => option!.click());
  }
  await choose('save_result', 'ask'); await choose('first / lookup', 'allow'); await choose('second / lookup', 'deny');
  await click('发布新版本');
  expect(submitted).toMatchObject({ baseRevision: 1, nativeTools: ['read'], toolPolicies: { save_result: 'ask' },
    mcpTools: [{ ...mcpTools[0], policy: 'allow' }, { ...mcpTools[1], policy: 'deny' }] });
});

it('derives an official preset with an automatically allocated personal identity', async () => {
  const inherited = { nativeTools: ['glob'], tools: ['save_result'], toolPolicies: { save_result: 'ask' as const }, skills: {},
    mcpTools: [{ sourceId: 'source-a', toolName: 'lookup', policy: 'deny' as const }] };
  profile = { ...profile, ...inherited, source: 'official', runtimeVersion: 'ap-custom/v2', workerCount: 2 };
  let created: unknown;
  request = (path, init) => {
    if (path === base && init?.method === 'POST') {
      const body = JSON.parse(String(init.body)); created = body; profile = { ...initial, id: body.id, name: body.name }; return Response.json(profile, { status: 201 });
    }
  };
  await mount('/custom-agents/new?from=summary');
  await fill('名称', '个人摘要'); await click('创建配置');
  expect(created).toEqual({ id: expect.stringMatching(/^agent-[a-f0-9-]+$/), name: '个人摘要', model: initial.model, systemInstructions: initial.systemInstructions, fromPresetId: 'summary', ...inherited });
  expect(router.state.location.pathname).toBe(`/custom-agents/p/${profile.id}`);
});

it('opens the original legacy profile when a derivation URL is entered directly', async () => {
  profile = { ...profile, source: 'legacy' };
  await mount('/custom-agents/new?from=summary');
  expect(router.state.location.pathname).toBe('/custom-agents/p/summary');
  expect(host.querySelector('a[href*="?from="]')).toBeNull();
});

it.each([undefined, 'read', 'lookup'])('creates a new profile with auto ID and choice %s', async choice => {
  const mcp = { sourceId: 'old-source', toolName: 'lookup', policy: 'ask' } as const;
  const expected = { nativeTools: choice === 'read' ? ['read'] : [], tools: [], toolPolicies: {}, skills: {}, mcpTools: choice?.startsWith('lookup') ? [mcp] : [] };
  let saved: Profile;
  let created: unknown;
  let readBack = false;
  request = (path, init) => {
    if (path === '/v1/custom-agent-runtime/catalog') return Response.json({ capabilities: [
      { kind: 'nativeTool', name: 'read', status: 'declared' },
      { kind: 'nativeTool', name: 'bash', status: 'declared' },
      { kind: 'skill', name: 'sample-skill', status: 'declared' },
      { kind: 'mcp', name: 'lookup', sourceId: mcp.sourceId, policy: mcp.policy, status: 'declared' },
    ] });
    if (path === base && init?.method === 'POST') {
      created = JSON.parse(String(init.body));
      saved = { ...initial, ...JSON.parse(String(init.body)), revision: 1, runtimeVersion: 'ap-custom/v2' };
      return Response.json(saved, { status: 201 });
    }
    if (saved && path === `${base}/${saved.id}` && (!init?.method || init.method === 'GET')) {
      readBack = true;
      return Response.json(saved);
    }
  };
  await mount('/custom-agents/new');
  await click('选择能力');
  const option = () => [...document.querySelectorAll<HTMLButtonElement>('.cap-option')].find(el => el.querySelector('strong')?.textContent === choice)!;
  if (choice) {
    await click(choice === 'read' ? '原生工具' : 'MCP', document);
    await vi.waitFor(() => expect(option()).toBeDefined());
    await act(async () => option().click());
    await click('应用选择', document);
  } else { await click('取消', document); }
  await fill('名称', '个人摘要'); await fill('模型', initial.model); await fill('系统指令', initial.systemInstructions);
  expect(host.textContent).not.toContain('从网关挑选');
  await click('创建配置');
  expect(created).toEqual({ id: expect.stringMatching(/^agent-[a-f0-9-]+$/), name: '个人摘要', model: expect.stringMatching(/^[^/\s]+\/[^/\s]+$/), systemInstructions: initial.systemInstructions, ...expected });
  await vi.waitFor(async () => {
    await flush();
    expect(router.state.location.pathname).toBe(`/custom-agents/p/${saved.id}`);
    expect(readBack).toBe(true);
    const summary = host.querySelector('.profile-loadout')?.textContent;
    expect(summary).toContain(choice || '尚未选择能力');
  });
});

it('shows an available official release without fabricating r0; adoption is explicit', async () => {
  profile = { ...profile, source: 'official', revision: 0, availableVersion: 'v1' };
  let adopted: unknown;
  request = (path, init) => {
    if (path === `${base}/summary/adopt` && init?.method === 'POST') {
      adopted = JSON.parse(String(init.body)); profile = { ...profile, officialVersion: 'v1', revision: 1 }; return Response.json(profile);
    }
  };
  await mount('/custom-agents/p/summary');
  expect(host.querySelector('form :is(input, textarea):not([readonly])')).toBeNull();
  expect(host.textContent).not.toContain('r0'); expect(adopted).toBeUndefined();
  await click('采用官方版本 v1');
  expect(adopted).toEqual({ officialVersion: 'v1', baseRevision: 0 });
  expect(host.textContent).toContain('r1'); expect(host.textContent).not.toContain('采用官方版本 v1');
});

it('retains disabled assignments, but only offers owned enabled Workers for adding and automation', async () => {
  const workers = [{ id: 'A', ownerUserId: 'owner', customEnabled: true }, { id: 'B', ownerUserId: 'owner', customEnabled: true },
    { id: 'C', ownerUserId: 'owner', customEnabled: false }, { id: 'X', ownerUserId: 'another', customEnabled: true }];
  const assigned = new Set(['C']);
  request = (path, init) => {
    if (path === '/v1/containers?page_size=100') return Response.json({ items: workers.map(w => ({ ...w, name: `Worker ${w.id}`, status: 'running' })) });
    if (path === `${base}/summary/workers`) return Response.json([...assigned].map(id => ({ workerId: id, workerName: `Worker ${id}`, name: profile.name, profileId: profile.id, revision: 1, source: profile.source })));
    if (path === '/v1/containers/B/custom-agent-profiles/summary' && init?.method === 'PUT') { assigned.add('B'); return new Response(null, { status: 204 }); }
    if (path === '/v1/containers/C/custom-agent-profiles/summary' && init?.method === 'DELETE') { assigned.delete('C'); return new Response(null, { status: 204 }); }
    if (path === '/v1/agent-event-rules') return Response.json([
      { id: 'needs-retargeting', enabled: true, workerId: 'C', definitionId: 'summary', source: 'fixture', eventType: 'build' },
      { id: 'other-profile', enabled: true, workerId: 'C', definitionId: 'other' },
      { id: 'paused-rule', enabled: false, workerId: 'C', definitionId: 'summary' },
    ]);
  };
  await mount('/custom-agents/p/summary?tab=automation');
  const choose = await vi.waitFor(async () => { await flush(); const link = [...host.querySelectorAll('a')].find(a => a.textContent === '选择使用环境'); expect(link).toBeDefined(); return link!; });
  await act(async () => choose.click()); await flush();
  const choices = () => [...document.querySelectorAll<HTMLButtonElement>('ul[aria-label="使用环境"] button')];
  expect(choices().map(el => el.getAttribute('aria-label'))).toEqual(['移除 Worker C', '添加 Worker A', '添加 Worker B']);
  expect(button('移除 Worker C', document).getAttribute('aria-pressed')).toBe('true');
  await click('添加 Worker B', document);
  expect(choices().map(el => el.getAttribute('aria-pressed'))).toEqual(['true', 'true', 'false']);
  await click('移除 Worker C', document);
  const dialog = [...document.querySelectorAll('[role="dialog"]')].find(el => el.textContent?.includes('确认移除'))!;
  expect(assigned.has('C')).toBe(true);
  expect([...dialog.querySelectorAll('.ca-impact-list li')].map(el => el.textContent)).toEqual(['事件规则fixture / build']);
  await click('确认移除', dialog); expect(choices().map(el => el.getAttribute('aria-label'))).toEqual(['移除 Worker B', '添加 Worker A']);
  await click('关闭', document);
  expect(router.state.location.search).toBe('?tab=automation');
  expect(button('添加定时计划').disabled).toBe(false);
});

it('separates actual Worker evidence from unconfirmed declarations, without offering a setting change', async () => {
  let configured = false;
  const secondary = { ...initial, id: 'secondary', name: '巡检助手' };
  request = (path) => {
    if (path === '/v1/containers/A/custom-agent-runtime/capabilities') return Response.json({
      runtime: { enabled: true, state: 'ready', observedVersion: 'runner-v1' },
      capabilities: [
        { kind: 'tool', name: 'save_result', version: 'v1', status: 'installed', policy: 'allow' },
        { kind: 'mcp', name: 'lookup', version: configured ? '2025-03-26' : 'undetermined-protocol', status: configured ? 'configured' : 'unconfigured', policy: 'allow' },
      ],
    });
    if (path === '/v1/containers/A/custom-agent-profiles') return Response.json([{ workerId: 'A', workerName: 'A', profileId: initial.id, name: initial.name, source: initial.source, revision: 1 }]);
    if (path === `${base}?source=all`) return Response.json([secondary, initial]);
  };
  await mount('/worker');
  await vi.waitFor(async () => {
    await flush();
    const choices = [...host.querySelectorAll('ul[aria-label="此 Worker 的助手"] button')];
    expect(choices.map(el => [el.getAttribute('aria-label'), el.getAttribute('aria-pressed')])).toEqual([['移除 摘要助手', 'true'], ['添加 巡检助手', 'false']]);
  });
  const initialRuntimeCalls = vi.mocked(fetch).mock.calls
    .map(([path]) => String(path))
    .filter(path => path.includes('/custom-agent-runtime'));
  expect(initialRuntimeCalls).toEqual(['/v1/containers/A/custom-agent-runtime/capabilities']);
  const observed = host.querySelector('[aria-label="Worker 实测能力"]')!;
  expect(observed.querySelector('[aria-label="自定义工具"]')?.textContent).toContain('save_result');
  expect(observed.querySelector('[aria-label="MCP"]')).toBeNull();
  expect(observed.querySelector('details')?.textContent).toContain('lookup');
  expect(host.textContent).not.toMatch(/runner-v1|undetermined-protocol|关闭自定义 Agent|启用自定义 Agent/);
  configured = true;
  await click('刷新 Worker 实测能力');
  expect(observed.querySelector('[aria-label="MCP"]')?.textContent).toContain('lookup');
  expect(observed.textContent).not.toMatch(/已安装|已配置|允许/);
  expect(host.querySelector('[role="alert"]')).toBeNull();
  expect(vi.mocked(fetch).mock.calls.map(([path]) => path)).not.toContain('/v1/custom-agent-runtime/catalog');
});

it('keeps the official resource rail available across catalog filters and handles empty official presets cleanly', async () => {
  let skillVersion = 'v1';
  request = (path) => {
    if (path === `${base}?source=all`) return Response.json([initial]);
    if (path === `${base}?source=official`) return Response.json([]);
    if (path === '/v1/custom-agent-runtime/catalog') return Response.json({ capabilities: [
      { kind: 'skill', name: 'sample-skill', version: skillVersion, status: 'declared' }, { kind: 'tool', name: 'save_result', version: 'v1', status: 'declared', policy: 'allow' },
      { kind: 'mcp', name: 'lookup', version: '2025-03-26', status: 'declared', policy: 'allow' },
    ] });
  };
  await mount('/custom-agents');
  const layout = () => host.querySelector('.ca-catalog-layout');
  const rail = () => host.querySelector('[aria-label="Custom 资源"]');
  expect(host.querySelector('a[href="/custom-agents/p/summary"]')).not.toBeNull();
  expect(layout()?.getAttribute('data-rail')).toBe('closed');
  await click('可用能力');
  expect(layout()?.getAttribute('data-rail')).toBe('open');
  expect(rail()?.querySelector('[aria-label="Skill"]')?.textContent).toContain('v1');
  expect(rail()?.querySelector('[aria-label="自定义工具"]')?.textContent).toContain('save_result');
  expect(rail()?.querySelector('[aria-label="MCP"]')?.textContent).toContain('协议 2025-03-26');
  skillVersion = 'v2'; await click('刷新 Custom 资源');
  expect(rail()?.querySelector('[aria-label="Skill"]')?.textContent).toContain('v2');
  expect(rail()?.textContent).not.toMatch(/已安装|已配置|允许/);
  await click('收起可用能力'); expect(layout()?.getAttribute('data-rail')).toBe('closed');
  await click('官方');
  expect(host.querySelector('a[href="/custom-agents/p/summary"]')).toBeNull();
  expect(host.textContent).toContain('暂无官方预设');
  await click('可用能力');
  expect(layout()?.getAttribute('data-rail')).toBe('open');
  expect(rail()?.querySelector('[aria-label="Skill"]')?.textContent).toContain('v2');
  await click('查看全部配置');
  expect(host.querySelector('a[href="/custom-agents/p/summary"]')).not.toBeNull();
});

it.each(['disabled', 'failed assignment read'] as const)('never offers additions on a %s Worker view', async mode => {
  const enabled = mode !== 'disabled';
  request = path => {
    if (path === '/v1/containers/A/custom-agent-profiles') return enabled
      ? Response.json({ error: { message: '无法读取分配' } }, { status: 503 })
      : Response.json([{ profileId: initial.id, name: initial.name, workerId: 'A', source: 'mine', revision: 1 }]);
    if (path === `${base}?source=all`) return Response.json([initial]);
    if (path === '/v1/containers/A/custom-agent-runtime/capabilities') return Response.json({
      runtime: { enabled, state: enabled ? 'ready' : 'disabled' },
      capabilities: [],
    });
  };
  await mount('/worker');
  expect(host.querySelector('button[aria-label^="添加 "]')).toBeNull();
  if (enabled) expect(host.querySelector('[role="alert"]')?.textContent).toContain('无法读取分配');
  else expect(button('移除 摘要助手').disabled).toBe(false);
});

it('publishes r2 without changing the r1 snapshot displayed by history', async () => {
  const history = [profile];
  request = (path, init) => {
    if (path !== `${base}/summary/versions`) return;
    if (init?.method !== 'POST') return Response.json(history);
    const change = JSON.parse(String(init.body));
    if (change.baseRevision !== profile.revision) return new Response(null, { status: 409 });
    profile = { ...profile, name: change.name, model: change.model, systemInstructions: change.systemInstructions, revision: profile.revision + 1 };
    history.unshift(profile);
    return Response.json(profile, { status: 201 });
  };
  await mount('/custom-agents/p/summary'); await fill('模型', 'example/next'); await click('发布新版本');
  expect(input('模型').value).toBe('example/next');
  await click('版本记录');
  await click('查看 r1', document);
  const snapshot = document.querySelector('[role="dialog"]');
  expect(snapshot?.textContent).toContain('example/model');
  expect(snapshot?.textContent).not.toContain('example/next');
});

it('shows deletion impact from the catalog and removes the row only after dependencies are resolved', async () => {
  const official: Profile = { ...initial, id: 'official-preset', name: '官方预设', source: 'official' };
  const assignment = { workerId: 'A', workerName: '环境 A', profileId: profile.id, name: profile.name, source: profile.source, revision: 1 };
  let blocked = true;
  let deleted = false;
  request = (path, init) => {
    if (path === `${base}?source=all`) return Response.json(deleted ? [official] : [profile, official]);
    if (path === '/v1/custom-agent-runtime/catalog') return Response.json({ capabilities: [] });
    if (path === `${base}/summary/deletion-impact`) return Response.json({
      revision: 1, workers: blocked ? [assignment] : [], eventRuleIds: [], scheduleIds: [], activeRunIds: [],
    });
    if (path === `${base}/summary?baseRevision=1` && init?.method === 'DELETE') {
      deleted = true;
      return new Response(null, { status: 204 });
    }
  };
  await mount('/custom-agents');
  expect(host.querySelector('[aria-label="删除 官方预设"]')).toBeNull();
  await click('删除 摘要助手');
  expect(document.querySelector('[role="dialog"]')?.textContent).toContain('环境 A');
  expect(button('确认删除', document).disabled).toBe(true);
  blocked = false;
  await click('重新检查', document);
  await click('确认删除', document);
  expect(deleted).toBe(true);
  expect(host.querySelector('[aria-label="删除 摘要助手"]')).toBeNull();
  expect(host.textContent).toContain('官方预设');
});

it('refreshes a stale deletion confirmation and leaves the editor only after successful deletion', async () => {
  let revision = 1;
  const attempts: string[] = [];
  request = (path, init) => {
    if (path === `${base}/summary/deletion-impact`) return Response.json({
      revision, workers: [], eventRuleIds: [], scheduleIds: [], activeRunIds: [],
    });
    if (init?.method === 'DELETE') {
      attempts.push(path);
      if (path === `${base}/summary?baseRevision=1`) {
        revision = 2;
        return Response.json({ code: 'CONFLICT', message: 'profile revision changed' }, { status: 409 });
      }
      return new Response(null, { status: 204 });
    }
    if (path === `${base}?source=all`) return Response.json([]);
    if (path === '/v1/custom-agent-runtime/catalog') return Response.json({ capabilities: [] });
  };
  await mount('/custom-agents/p/summary');
  await fill('名称', '未发布修改');
  await click('删除配置');
  await click('确认删除', document);
  expect(router.state.location.pathname).toBe('/custom-agents/p/summary');
  expect(document.querySelector('[role="dialog"]')?.textContent).toContain('r2');
  await click('确认删除', document);
  expect(attempts).toEqual([`${base}/summary?baseRevision=1`, `${base}/summary?baseRevision=2`]);
  expect(router.state.location.pathname).toBe('/custom-agents');
});

it('blocks Enter-key form submission in RunHistory when lookup is not a valid UUID', async () => {
  request = (path) => {
    if (path === '/v1/agent-runs?workerId=A') return Response.json({ items: [] });
  };
  await mount('/runs?tab=runs');
  const lookup = host.querySelector<HTMLInputElement>('#run-lookup')!;
  const form = lookup.closest('form')!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(lookup, 'not-a-uuid');
    lookup.dispatchEvent(new Event('input', { bubbles: true }));
  });
  expect(host.querySelector<HTMLButtonElement>('button[type="submit"]')!.disabled).toBe(true);
  await act(async () => {
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await delay(10);
  });
  expect(router.state.location.search).toBe('?tab=runs');
});
