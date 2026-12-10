import { useEffect, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, Navigate, useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { Dialog, ErrorBanner, Icon, Loading, SelectMenu, useUnsavedChanges } from '../../shared/ui';
import { getSession } from '../../shared/auth';
import { ApiError } from '../../api/client';
import { adoptVersion, catalog, createProfile, profileDetail, profileRoute, publishVersion, revisionLabel, sourceLabel, versions, type Profile, type Catalog } from './api';
import { ProfileWorkers } from './Assignments';
import { DeleteProfileDialog } from './DeleteProfileDialog';
import '../assembly/config-pages.css';
import './profile-editor.css';

const tabs = [{ key: 'config', label: '配置' }, { key: 'automation', label: '自动化' }] as const;
const levels = ['auto', 'off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'] as const satisfies readonly NonNullable<Profile['thinkingLevel']>[];
const thinkingOptions = [{ value: '', label: 'default' }, ...levels.map(value => ({ value, label: value }))];
export default function ProfileEditor() {
  const { id } = useParams();
  const [params, setParams] = useSearchParams();
  const tab = id ? tabs.find(t => t.key === params.get('tab'))?.key ?? 'config' : 'config';
  const [panel, setPanel] = useState<'workers' | 'history' | 'delete' | null>(null);
  const [deleted, setDeleted] = useState(false);
  const usage = panel === 'workers' || params.get('tab') === 'workers' || params.get('panel') === 'workers';
  const closePanel = () => {
    setPanel(null);
    if (params.get('tab') === 'workers') setParams({}, { replace: true });
    else if (params.has('panel')) setParams(prev => { prev.delete('panel'); return prev; }, { replace: true });
  };
  const from = id ? null : params.get('from');
  const sourceId = id ?? from;
  const detail = useQuery({ ...profileDetail(sourceId ?? ''), enabled: !!sourceId });
  const account = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  if (deleted) return <Navigate to="/custom-agents" replace />;
  return <div className="page profile-editor"><div><Link className="back-link" to="/custom-agents"><Icon name="arrow-left" size={14} /> 自定义 Agent</Link></div>
    <ErrorBanner error={detail.error || account.error} />
    {sourceId && (!detail.data || (detail.error instanceof ApiError && detail.error.status === 404)) ? detail.isPending ? <Loading label="正在读取配置…" /> : <button className="btn" onClick={() => void detail.refetch()}>重试</button> : <>
      <header className="section-head"><div className="profile-identity">
        <span className="profile-emblem"><Icon name={id && detail.data?.source === 'official' ? 'official-agent' : 'agent'} size={23} weight="duotone" /></span>
        <div><div className="profile-title"><h2>{id ? detail.data?.name : from ? '派生个人配置' : '新建个人配置'}</h2>
          {id && detail.data && <span className="profile-tag">{sourceLabel[detail.data.source]}</span>}</div>
          {id && detail.data && <div className="profile-origin"><code>{detail.data.id}</code><span>{revisionLabel(detail.data)}</span></div>}
        </div></div>
        {id && detail.data && <div className="profile-actions">
          <button type="button" className="btn btn-ghost" onClick={() => setPanel('history')}><Icon name="history" size={15} />版本记录</button>
          <button type="button" className="btn" aria-label="使用环境" onClick={() => setPanel('workers')}><Icon name="server" size={15} />使用环境 <span className="profile-count">{detail.data.workerCount}</span></button>
          {detail.data.source !== 'mine' && <Link className={tab === 'config' ? 'btn btn-primary' : 'btn btn-ghost'} to={`/custom-agents/new?from=${encodeURIComponent(id)}`}><Icon name="derive" size={15} /> 派生为个人配置</Link>}
          {canDeleteProfile(detail.data) && <button type="button" className="btn btn-ghost config-danger" onClick={() => setPanel('delete')}><Icon name="trash" size={15} />删除配置</button>}
        </div>}
      </header>
      {id && <nav className="config-tabs" aria-label="配置详情">{tabs.map(t =>
        <button type="button" key={t.key} className={`config-tab${tab === t.key ? ' active' : ''}`}
          aria-current={tab === t.key ? 'page' : undefined} onClick={() => setParams(t.key === 'config' ? {} : { tab: t.key })}>{t.label}</button>
      )}</nav>}
      {tab === 'config'
        ? <ProfileForm key={`${id ? 'edit' : 'new'}:${sourceId ?? ''}`} profile={detail.data} creating={!id} />
        : detail.data && <ProfileWorkers key={id} profile={detail.data} ownerId={account.data?.id} tab="automation" />}
      {id && usage && detail.data && <Dialog title="使用环境" onDismiss={closePanel}><ProfileWorkers profile={detail.data} ownerId={account.data?.id} tab="workers" /></Dialog>}
      {id && panel === 'history' && <RevisionHistory key={id} id={id} onClose={closePanel} />}
      {id && panel === 'delete' && detail.data && <DeleteProfileDialog profile={detail.data} onDismiss={closePanel} onDeleted={() => setDeleted(true)} />}
    </>}
  </div>;
}

type Selections = Required<Pick<Profile, 'nativeTools' | 'tools' | 'toolPolicies' | 'skills' | 'mcpTools'>>;
const emptySelections: Selections = { nativeTools: [], tools: [], toolPolicies: {}, skills: {}, mcpTools: [] };
type Capability = Catalog['capabilities'][number];
type Policy = NonNullable<Capability['policy']>;
const policyLabels = { allow: '直接允许', ask: '需审批', deny: '直接拒绝' } satisfies Record<Policy, string>;
const policyOptions = (['allow', 'ask', 'deny'] as const).map(value => ({ value, label: policyLabels[value] }));
const capabilityKinds = [
  { kind: 'nativeTool', label: '原生工具' }, { kind: 'tool', label: '自定义工具' },
  { kind: 'skill', label: 'Skills' }, { kind: 'mcp', label: 'MCP 工具' },
] as const;
type Draft = Pick<Profile, 'id' | 'name' | 'model' | 'thinkingLevel' | 'systemInstructions'> & { baseRevision: number; selections?: Selections };

function toggleCapability(selected: Selections, cap: Capability, checked: boolean): Selections {
  const toggle = (items: string[]) => checked ? [...items, cap.name] : items.filter(item => item !== cap.name);
  if (cap.kind === 'nativeTool') return { ...selected, nativeTools: toggle(selected.nativeTools) };
  if (cap.kind === 'skill') {
    const skills = { ...selected.skills };
    if (checked) skills[cap.name] = '';
    else delete skills[cap.name];
    return { ...selected, skills };
  }
  if (cap.kind === 'tool' && cap.policy) {
    const toolPolicies = { ...selected.toolPolicies };
    if (checked) toolPolicies[cap.name] = cap.policy;
    else delete toolPolicies[cap.name];
    return { ...selected, tools: toggle(selected.tools), toolPolicies };
  }
  if (cap.kind === 'mcp' && cap.sourceId && cap.policy) {
    const mcpTools = checked ? [...selected.mcpTools, { sourceId: cap.sourceId, toolName: cap.name, policy: cap.policy }]
      : selected.mcpTools.filter(tool => tool.sourceId !== cap.sourceId || tool.toolName !== cap.name);
    return { ...selected, mcpTools };
  }
  return selected;
}

function changePolicy(selected: Selections, cap: Capability, policy: Policy): Selections {
  if (cap.kind === 'tool') return { ...selected, toolPolicies: { ...selected.toolPolicies, [cap.name]: policy } };
  return { ...selected, mcpTools: selected.mcpTools.map(tool =>
    tool.sourceId === cap.sourceId && tool.toolName === cap.name ? { ...tool, policy } : tool) };
}

function isSelected(selected: Selections, cap: Capability): boolean {
  switch (cap.kind) {
    case 'nativeTool': return selected.nativeTools.includes(cap.name);
    case 'tool': return selected.tools.includes(cap.name);
    case 'skill': return Object.prototype.hasOwnProperty.call(selected.skills, cap.name);
    case 'mcp': return selected.mcpTools.some(tool => tool.sourceId === cap.sourceId && tool.toolName === cap.name);
  }
}
function ProfileForm({ profile, creating }: { profile?: Profile; creating: boolean }) {
  const client = useQueryClient();
  const go = useNavigate();
  const [draft, setDraft] = useState<Draft | null>(null);
  const original: Draft = { id: creating ? '' : profile!.id, name: creating && profile ? `${profile.name}（个人副本）` : profile?.name ?? '',
    model: profile?.model ?? '', thinkingLevel: profile?.thinkingLevel, systemInstructions: profile?.systemInstructions ?? '', baseRevision: profile?.revision ?? 0 };
  const values = draft ?? original;
  const readOnly = !creating && profile?.source !== 'mine';
  const inventory = useQuery({ ...catalog(), enabled: !readOnly });
  const legacyCopy = creating && profile?.source === 'legacy';
  const selected = values.selections ?? (legacyCopy ? emptySelections : {
    nativeTools: profile?.nativeTools ?? [], tools: profile?.tools ?? [], toolPolicies: profile?.toolPolicies ?? {},
    skills: profile?.skills ?? {}, mcpTools: profile?.runtimeVersion === 'ap-custom/v1' ? [] : profile?.mcpTools ?? [],
  });
  const dirty = draft !== null && (values.id !== original.id || values.name !== original.name || values.model !== original.model || values.thinkingLevel !== original.thinkingLevel || values.systemInstructions !== original.systemInstructions || values.selections !== undefined);
  const save = useMutation({ mutationFn: () => {
    const fields = { name: values.name.trim(), model: values.model.trim(), thinkingLevel: values.thinkingLevel, systemInstructions: values.systemInstructions,
      ...(legacyCopy || creating && profile?.runtimeVersion === 'ap-custom/v2' ? selected : values.selections) };
    if (creating) return createProfile({ id: values.id.trim(), ...fields, ...(profile?.source === 'official' ? { fromPresetId: profile.id } : {}) });
    return publishVersion(values.id, { ...fields, baseRevision: values.baseRevision });
  }, onSuccess: (saved) => {
    client.setQueryData(profileDetail(saved.id).queryKey, saved);
    void client.invalidateQueries({ queryKey: ['custom-agents'] });
  }, onError: err => {
    if (!creating && err instanceof ApiError && err.status === 409) void client.invalidateQueries({ queryKey: profileDetail(values.id).queryKey });
  } });
  const adopt = useMutation({ mutationFn: (p: Profile) => adoptVersion(p.id, { officialVersion: p.availableVersion!, baseRevision: p.revision }), onSuccess: saved => {
    client.setQueryData(profileDetail(saved.id).queryKey, saved);
    void client.invalidateQueries({ queryKey: ['custom-agents'] });
  } });
  const unsaved = useUnsavedChanges(dirty && !save.isPending && !save.isSuccess);
  // Navigate after the successful render releases the draft's route blocker.
  useEffect(() => {
    if (creating && save.isSuccess) void go(profileRoute(save.data.id), { replace: true });
  }, [creating, save.isSuccess, save.data, go]);
  const disabled = readOnly || save.isPending;
  const canPublish = !disabled && dirty && !!values.name.trim() && !!values.model.trim() && !!values.id.trim() && !!values.systemInstructions.trim();
  function change<K extends keyof Omit<Draft, 'baseRevision'>>(field: K, value: Draft[K]) {
    save.reset(); setDraft({ ...values, [field]: value });
  }
  return <>{unsaved}<form className={`profile-form${readOnly ? ' profile-sheet' : ' profile-compose'}`} onSubmit={e => {
    e.preventDefault(); if (!canPublish) return;
    save.mutate(undefined, { onSuccess: () => setDraft(null) });
  }}>
    {readOnly && profile?.source === 'official' && profile.availableVersion && profile.availableVersion !== profile.officialVersion &&
      <div className="profile-upgrade"><button type="button" className="btn" disabled={adopt.isPending} onClick={() => adopt.mutate(profile)}>{adopt.isPending ? '采用中…' : `采用官方版本 ${profile.availableVersion}`}</button></div>}
    <ErrorBanner error={adopt.error} />
    <ErrorBanner error={save.error} />
    {!readOnly && <div className="profile-fields"><label className="form-field"><span>名称</span><input required value={values.name} disabled={save.isPending} onChange={e => change('name', e.target.value)} /></label>
      {creating && <label className="form-field"><span>配置 ID</span><input className="mono" autoComplete="off" required disabled={save.isPending} value={values.id} onChange={e => change('id', e.target.value)} /></label>}</div>}
    <div className="profile-body">
      {readOnly ? <section className="profile-prompt"><h3><Icon name="instructions" size={18} />系统指令</h3><p>{values.systemInstructions}</p></section> :
        <label className="form-field profile-write"><span>系统指令</span><textarea required rows={8} value={values.systemInstructions} disabled={save.isPending} onChange={e => change('systemInstructions', e.target.value)} /></label>}
      {readOnly ? <dl className="profile-specs"><div><dt>模型</dt><dd className="mono">{values.model}</dd></div><div><dt>思考强度</dt><dd>{values.thinkingLevel ?? 'default'}</dd></div></dl> :
        <div className="profile-settings"><label className="form-field"><span>模型</span><input className="mono" required placeholder="provider/model" value={values.model} disabled={save.isPending} onChange={e => change('model', e.target.value)} /></label>
          <div className="form-field"><span>思考强度</span><SelectMenu ariaLabel="思考强度" options={thinkingOptions} value={values.thinkingLevel ?? ''} disabled={save.isPending}
            onChange={value => change('thinkingLevel', levels.find(level => level === value))} /></div></div>}
    </div>
    {readOnly && profile ? <ProfileSelectionSummary profile={profile} /> : <section aria-label="能力选择">
      <ErrorBanner error={inventory.error} />
      {inventory.data && capabilityKinds.map(group => {
        const items = inventory.data.capabilities.filter(cap => cap.kind === group.kind);
        return items.length > 0 && <fieldset key={group.kind} disabled={disabled}><legend>{group.label}</legend>
          {items.map(cap => {
            const checked = isSelected(selected, cap);
            const policy = cap.kind === 'tool' ? selected.toolPolicies[cap.name]
              : cap.kind === 'mcp' ? selected.mcpTools.find(tool => tool.sourceId === cap.sourceId && tool.toolName === cap.name)?.policy : undefined;
            return <div key={`${cap.sourceId ?? ''}:${cap.name}`}>
              <label><input type="checkbox" checked={checked} onChange={e => change('selections', toggleCapability(selected, cap, e.target.checked))} />
                {cap.name}{cap.sourceId && <small> · {cap.sourceId}</small>}</label>
              {checked && policy && <select aria-label={`${cap.sourceId ? `${cap.sourceId} / ` : ''}${cap.name} 执行策略`}
                value={policy} onChange={e => {
                  const choice = policyOptions.find(option => option.value === e.target.value);
                  if (choice) change('selections', changePolicy(selected, cap, choice.value));
                }}>{policyOptions.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</select>}
            </div>;
          })}
        </fieldset>;
      })}
      {legacyCopy ? <p>新配置使用 v2，不继承旧版内联 Skill 或仅供指令调用的 MCP 工具。需要的能力请在这里选择。</p>
        : profile?.runtimeVersion === 'ap-custom/v1' && <p>更改能力选择会发布 v2。旧版仅供指令调用的 MCP 工具需要重新选择。</p>}
    </section>}
    {!readOnly && <div className="section-head"><div className="profile-origin" role="status">
      {dirty && !creating ? `未发布 · 基于 r${values.baseRevision} · ${profile?.workerCount} 台 Worker` : creating && profile ? `源自 ${profile.name} · ${revisionLabel(profile)}` : save.isSuccess && !dirty && save.data.revision === profile?.revision ? `已发布 r${profile.revision}` : null}
    </div><div className="profile-actions">
      {dirty && <button type="button" className="btn btn-ghost" disabled={save.isPending} onClick={() => { setDraft(null); save.reset(); }}>放弃更改</button>}
      <button className="btn btn-primary" type="submit" disabled={!canPublish}>{save.isPending ? '发布中…' : creating ? '创建并发布 r1' : '发布新版本'}</button>
    </div></div>}
  </form></>;
}

function ProfileSelectionSummary({ profile }: { profile: Profile }) {
  const choices = [
    ...(profile.nativeTools ?? []), ...(profile.tools ?? []).map(name => {
      const policy = profile.toolPolicies?.[name];
      return policy ? `${name}（${policyLabels[policy]}）` : name;
    }), ...Object.keys(profile.skills ?? {}),
    ...(profile.mcpTools ?? []).map(tool => `${tool.sourceId}:${tool.toolName}（${policyLabels[tool.policy]}）`),
  ];
  return <div><h3>所选能力</h3><p>{choices.join(' · ') || '无'}</p></div>;
}

function RevisionHistory({ id, onClose }: { id: string; onClose: () => void }) {
  const list = useQuery(versions(id));
  const [snapshot, setSnapshot] = useState<Profile | null>(null);
  return <Dialog title={snapshot ? `版本快照 · r${snapshot.revision}` : '版本记录'} onDismiss={onClose}>
    {snapshot ? <div className="stack"><button className="back-link" onClick={() => setSnapshot(null)}><Icon name="arrow-left" size={14} /> 版本记录</button>
      <dl className="profile-specs"><div><dt>模型</dt><dd className="mono">{snapshot.model}</dd></div><div><dt>思考强度</dt><dd>{snapshot.thinkingLevel ?? 'default'}</dd></div></dl>
      <div className="profile-prompt"><h3>{snapshot.name} · 系统指令</h3><p>{snapshot.systemInstructions}</p></div><ProfileSelectionSummary profile={snapshot} /></div> : <>
      <ErrorBanner error={list.error} />{list.isPending ? <Loading /> : list.data?.length ? <ol className="profile-history">{list.data.map((p, i, entries) => {
        const prev = entries[i + 1];
        const changes = prev && [p.name !== prev.name && '名称已修改', p.model !== prev.model && `模型：${p.model}`,
          p.thinkingLevel !== prev.thinkingLevel && `思考强度：${prev.thinkingLevel ?? 'default'} → ${p.thinkingLevel ?? 'default'}`,
          p.systemInstructions !== prev.systemInstructions && '系统指令已修改'].filter(Boolean).join(' · ');
        return <li key={p.revision}><button type="button" aria-label={`查看 r${p.revision}`} onClick={() => setSnapshot(p)}><strong>r{p.revision}</strong><span>{p.name}</span><small className="muted">{changes || p.model}</small><Icon name="arrow-right" size={15} /></button></li>;
      })}</ol> : list.isSuccess && <p className="muted">尚无发布记录</p>}</>}
  </Dialog>;
}
