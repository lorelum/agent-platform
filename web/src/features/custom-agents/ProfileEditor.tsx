import { useEffect, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, Navigate, useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { Dialog, ErrorBanner, Icon, Loading, SelectMenu, useUnsavedChanges } from '../../shared/ui';
import { getSession } from '../../shared/auth';
import { ApiError } from '../../api/client';
import { adoptVersion, canDeleteProfile, createProfile, profileDetail, profileRoute, publishVersion, revisionLabel, sourceLabel, versions, type Profile } from './api';
import { CapabilityPicker, SelectionSummary, type Selections } from './CapabilityPicker';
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
  if (from && detail.data && detail.data.source !== 'official') return <Navigate to={profileRoute(from)} replace />;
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
          {detail.data.source === 'official' && <Link className={tab === 'config' ? 'btn btn-primary' : 'btn btn-ghost'} to={`/custom-agents/new?from=${encodeURIComponent(id)}`}><Icon name="derive" size={15} /> 派生为个人配置</Link>}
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

type Draft = Pick<Profile, 'id' | 'name' | 'model' | 'thinkingLevel' | 'systemInstructions'> & { baseRevision: number; selections?: Selections };

function ProfileForm({ profile, creating }: { profile?: Profile; creating: boolean }) {
  const client = useQueryClient();
  const go = useNavigate();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [newId] = useState(() => creating ? `agent-${crypto.randomUUID()}` : '');
  const original: Draft = { id: creating ? newId : profile!.id, name: creating && profile ? `${profile.name}（个人副本）` : profile?.name ?? '',
    model: profile?.model ?? '', thinkingLevel: profile?.thinkingLevel, systemInstructions: profile?.systemInstructions ?? '', baseRevision: profile?.revision ?? 0 };
  const values = draft ?? original;
  const readOnly = !creating && profile?.source !== 'mine';
  const [picking, setPicking] = useState(false);
  const selected = values.selections ?? {
    nativeTools: profile?.nativeTools ?? [], tools: profile?.tools ?? [], toolPolicies: profile?.toolPolicies ?? {},
    skills: profile?.skills ?? {}, mcpTools: profile?.runtimeVersion === 'ap-custom/v1' ? [] : profile?.mcpTools ?? [],
  };
  const dirty = draft !== null && (values.id !== original.id || values.name !== original.name || values.model !== original.model || values.thinkingLevel !== original.thinkingLevel || values.systemInstructions !== original.systemInstructions || values.selections !== undefined);
  const save = useMutation({ mutationFn: () => {
    const fields = { name: values.name.trim(), model: values.model.trim(), thinkingLevel: values.thinkingLevel, systemInstructions: values.systemInstructions, ...(creating && profile?.runtimeVersion !== 'ap-custom/v1' ? selected : values.selections) };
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
  const canPublish = !disabled && (creating || dirty) && !!values.name.trim() && !!values.model.trim() && !!values.systemInstructions.trim();
  function change<K extends keyof Omit<Draft, 'baseRevision'>>(field: K, value: Draft[K]) {
    save.reset(); setDraft({ ...values, [field]: value });
  }
  return <>{unsaved}<form className="profile-form" onSubmit={e => {
    e.preventDefault(); if (!canPublish) return;
    save.mutate(undefined, { onSuccess: () => setDraft(null) });
  }}>
    {readOnly && profile?.source === 'official' && profile.availableVersion && profile.availableVersion !== profile.officialVersion &&
      <div className="profile-upgrade"><button type="button" className="btn" disabled={adopt.isPending} onClick={() => adopt.mutate(profile)}>{adopt.isPending ? '采用中…' : `采用官方版本 ${profile.availableVersion}`}</button></div>}
    <ErrorBanner error={adopt.error} />
    <ErrorBanner error={save.error} />
    <div className="profile-surface"><div className="profile-body">
      <section className="profile-prompt">
        {readOnly ? <><h3><Icon name="instructions" size={17} />系统指令</h3><p>{values.systemInstructions}</p></> :
          <label className="form-field"><span><Icon name="instructions" size={17} />系统指令</span><textarea required rows={10} value={values.systemInstructions} disabled={save.isPending} onChange={e => change('systemInstructions', e.target.value)} /></label>}
      </section>
      <aside className="profile-settings"><h3><Icon name="settings" size={17} />基本配置</h3>
        {readOnly ? <dl className="profile-specs"><div><dt>模型</dt><dd>{values.model}</dd></div><div><dt>思考强度</dt><dd>{values.thinkingLevel ?? 'default'}</dd></div></dl> : <>
          <label className="form-field"><span>名称</span><input required value={values.name} disabled={save.isPending} onChange={e => change('name', e.target.value)} /></label>
          <label className="form-field"><span>模型</span><input required placeholder="provider/model" value={values.model} disabled={save.isPending} onChange={e => change('model', e.target.value)} /></label>
          <div className="form-field"><span>思考强度</span><SelectMenu ariaLabel="思考强度" options={thinkingOptions} value={values.thinkingLevel ?? ''} disabled={save.isPending}
            onChange={value => change('thinkingLevel', levels.find(level => level === value))} /></div></>}
      </aside>
    </div>
    <section className="profile-loadout"><header className="section-head"><h3><Icon name="package" size={17} />所选能力</h3>
      {!readOnly && <button type="button" className="btn btn-small" disabled={disabled} onClick={() => setPicking(true)}><Icon name="plus" size={15} />选择能力</button>}</header>
      <SelectionSummary value={readOnly && profile ? profile : selected} onPolicyChange={disabled ? undefined : (name, sourceId, policy) => {
        if (sourceId) {
          const mcpTools = selected.mcpTools.map(tool => tool.sourceId === sourceId && tool.toolName === name ? { ...tool, policy } : tool);
          change('selections', { ...selected, mcpTools });
        } else {
          change('selections', { ...selected, toolPolicies: { ...selected.toolPolicies, [name]: policy } });
        }
      }} />
      {!readOnly && profile?.runtimeVersion === 'ap-custom/v1' && <p className="muted">更改能力选择会发布 v2。旧版仅供指令调用的 MCP 工具需要重新选择。</p>}
    </section></div>
    {picking && <CapabilityPicker initial={selected} onClose={() => setPicking(false)} onApply={selection => { change('selections', selection); setPicking(false); }} />}
    {!readOnly && <div className="section-head"><div className="profile-origin" role="status">
      {dirty && !creating ? `未发布 · 基于 r${values.baseRevision} · ${profile?.workerCount} 台 Worker` : creating && profile ? `源自 ${profile.name} · ${revisionLabel(profile)}` : save.isSuccess && !dirty && save.data.revision === profile?.revision ? `已发布 r${profile.revision}` : null}
    </div><div className="profile-actions">
      {dirty && <button type="button" className="btn btn-ghost" disabled={save.isPending} onClick={() => { setDraft(null); save.reset(); }}>放弃更改</button>}
      <button className="btn btn-primary" type="submit" disabled={!canPublish}>{save.isPending ? '发布中…' : creating ? '创建并发布 r1' : '发布新版本'}</button>
    </div></div>}
  </form></>;
}

function RevisionHistory({ id, onClose }: { id: string; onClose: () => void }) {
  const list = useQuery(versions(id));
  const [snapshot, setSnapshot] = useState<Profile | null>(null);
  return <Dialog title={snapshot ? `版本快照 · r${snapshot.revision}` : '版本记录'} onDismiss={onClose}>
    {snapshot ? <div className="stack"><button className="back-link" onClick={() => setSnapshot(null)}><Icon name="arrow-left" size={14} /> 版本记录</button>
      <dl className="profile-specs"><div><dt>模型</dt><dd>{snapshot.model}</dd></div><div><dt>思考强度</dt><dd>{snapshot.thinkingLevel ?? 'default'}</dd></div></dl>
      <div className="profile-prompt"><h3>{snapshot.name} · 系统指令</h3><p>{snapshot.systemInstructions}</p></div><h3><Icon name="package" size={17} />所选能力</h3><SelectionSummary value={snapshot} /></div> : <>
      <ErrorBanner error={list.error} />{list.isPending ? <Loading /> : list.data?.length ? <ol className="profile-history">{list.data.map((p, i, entries) => {
        const prev = entries[i + 1];
        const changes = prev && [p.name !== prev.name && '名称已修改', p.model !== prev.model && `模型：${p.model}`,
          p.thinkingLevel !== prev.thinkingLevel && `思考强度：${prev.thinkingLevel ?? 'default'} → ${p.thinkingLevel ?? 'default'}`,
          p.systemInstructions !== prev.systemInstructions && '系统指令已修改'].filter(Boolean).join(' · ');
        return <li key={p.revision}><button type="button" aria-label={`查看 r${p.revision}`} onClick={() => setSnapshot(p)}><strong>r{p.revision}</strong><span>{p.name}</span><small className="muted">{changes || p.model}</small><Icon name="arrow-right" size={15} /></button></li>;
      })}</ol> : list.isSuccess && <p className="muted">尚无发布记录</p>}</>}
  </Dialog>;
}
