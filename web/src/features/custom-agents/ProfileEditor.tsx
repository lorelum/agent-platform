import { useEffect, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, Navigate, useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { ErrorBanner } from '@/components/Feedback';
import { Icon } from '@/components/Icon';
import { Field, Loading, PageShell } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { getSession } from '@/api/auth';
import { ApiError } from '@/api/client';
import { providedModels } from '@/features/agent-config/provided-models';
import { adoptVersion, canDeleteProfile, createProfile, profileDetail, profileRoute, publishVersion, revisionLabel, sourceLabel, versions, type Profile } from './api';
import { CapabilityPicker, SelectionSummary, type Selections } from './CapabilityPicker';
import { ProfileWorkers } from './Assignments';
import { DeleteProfileDialog } from './DeleteProfileDialog';

const tabs = [{ key: 'config', label: '配置' }, { key: 'automation', label: '自动化' }] as const;
const levels = ['auto', 'off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'] as const satisfies readonly NonNullable<Profile['thinkingLevel']>[];
const thinkingDescriptions: Record<(typeof levels)[number], string> = {
  auto: 'auto（自动调节）',
  off: 'off（关闭思考）',
  minimal: 'minimal（极简）',
  low: 'low（快速响应）',
  medium: 'medium（均衡）',
  high: 'high（深度思考）',
  xhigh: 'xhigh（超高深度）',
  max: 'max（最高深度）',
};
const thinkingOptions = [
  { value: '', label: 'default（跟随模型默认）' },
  ...levels.map((value) => ({ value, label: thinkingDescriptions[value] })),
];

export default function ProfileEditor() {
  const { id } = useParams();
  const [params, setParams] = useSearchParams();
  const tab = id ? tabs.find((t) => t.key === params.get('tab'))?.key ?? 'config' : 'config';
  const [panel, setPanel] = useState<'workers' | 'history' | 'delete' | null>(null);
  const [deleted, setDeleted] = useState(false);
  const usage = panel === 'workers' || params.get('tab') === 'workers' || params.get('panel') === 'workers';

  const closePanel = () => {
    setPanel(null);
    if (params.get('tab') === 'workers') setParams({}, { replace: true });
    else if (params.has('panel')) setParams((prev) => { prev.delete('panel'); return prev; }, { replace: true });
  };

  const from = id ? null : params.get('from');
  const sourceId = id ?? from;
  const detail = useQuery({ ...profileDetail(sourceId ?? ''), enabled: !!sourceId });
  const account = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });

  if (deleted) return <Navigate to="/custom-agents" replace />;
  if (from && detail.data && detail.data.source !== 'official') return <Navigate to={profileRoute(from)} replace />;

  return (
    <PageShell>
      <div>
        <Link className="page-back" to="/custom-agents">
          <Icon name="arrow-left" size={14} />自定义 Agent
        </Link>
      </div>
      <ErrorBanner error={detail.error || account.error} />
      {sourceId && (!detail.data || (detail.error instanceof ApiError && detail.error.status === 404)) ? (
        detail.isPending ? (
          <Loading label="正在读取配置…" />
        ) : (
          <div>
            <button type="button" className="btn" onClick={() => void detail.refetch()}>重试</button>
          </div>
        )
      ) : (
        <>
          <header className="page-head">
            <div className="row" style={{ alignItems: 'flex-start', gap: 12 }}>
              <span className="skill-icon-badge" style={{ width: 40, height: 40 }}>
                <Icon name={id && detail.data?.source === 'official' ? 'official-agent' : 'agent'} size={20} weight="duotone" />
              </span>
              <div className="page-head-main">
                <div className="page-head-title-row">
                  <h2>{id ? detail.data?.name : from ? '派生个人配置' : '新建个人配置'}</h2>
                  {id && detail.data ? <span className="chip">{sourceLabel[detail.data.source]}</span> : null}
                </div>
                {id && detail.data ? (
                  <div className="row muted small">
                    <code className="mono">{detail.data.id}</code>
                    <span>{revisionLabel(detail.data)}</span>
                  </div>
                ) : null}
              </div>
            </div>
            {id && detail.data ? (
              <div className="page-actions">
                <button type="button" className="btn btn-ghost" onClick={() => setPanel('history')}>
                  <Icon name="history" size={15} />版本记录
                </button>
                <button type="button" className="btn" aria-label="使用环境" onClick={() => setPanel('workers')}>
                  <Icon name="server" size={15} />使用环境 <span className="chip">{detail.data.workerCount}</span>
                </button>
                {detail.data.source === 'official' ? (
                  <Link className={tab === 'config' ? 'btn btn-primary' : 'btn btn-ghost'} to={`/custom-agents/new?from=${encodeURIComponent(id)}`}>
                    <Icon name="derive" size={15} /> 派生为个人配置
                  </Link>
                ) : null}
                {canDeleteProfile(detail.data) ? (
                  <button type="button" className="btn btn-danger-ghost" onClick={() => setPanel('delete')}>
                    <Icon name="trash" size={15} />删除配置
                  </button>
                ) : null}
              </div>
            ) : null}
          </header>
          {id ? (
            <nav className="tabs" aria-label="配置详情">
              {tabs.map((t) => (
                <button
                  type="button"
                  key={t.key}
                  className={`tab${tab === t.key ? ' active' : ''}`}
                  aria-current={tab === t.key ? 'page' : undefined}
                  onClick={() => setParams(t.key === 'config' ? {} : { tab: t.key })}
                >
                  {t.label}
                </button>
              ))}
            </nav>
          ) : null}
          {tab === 'config' ? (
            <ProfileForm
              key={`${id ? 'edit' : 'new'}:${sourceId ?? ''}`}
              profile={detail.data}
              creating={!id}
              onOpenWorkers={id ? () => setPanel('workers') : undefined}
            />
          ) : detail.data ? (
            <ProfileWorkers key={id} profile={detail.data} ownerId={account.data?.id} tab="automation" />
          ) : null}
          {id && usage && detail.data ? (
            <Dialog title="使用环境" onDismiss={closePanel}>
              <ProfileWorkers profile={detail.data} ownerId={account.data?.id} tab="workers" />
            </Dialog>
          ) : null}
          {id && panel === 'history' ? <RevisionHistory key={id} id={id} onClose={closePanel} /> : null}
          {id && panel === 'delete' && detail.data ? (
            <DeleteProfileDialog profile={detail.data} onDismiss={closePanel} onDeleted={() => setDeleted(true)} />
          ) : null}
        </>
      )}
    </PageShell>
  );
}

type Draft = Pick<Profile, 'id' | 'name' | 'model' | 'thinkingLevel' | 'systemInstructions'> & { baseRevision: number; selections?: Selections };

function ProfileForm({
  profile,
  creating,
  onOpenWorkers,
}: {
  profile?: Profile;
  creating: boolean;
  onOpenWorkers?: () => void;
}) {
  const client = useQueryClient();
  const go = useNavigate();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [newId] = useState(() => creating ? `agent-${crypto.randomUUID()}` : '');
  const [showGatewayModels, setShowGatewayModels] = useState(false);
  const gatewayModels = useQuery({
    queryKey: ['provided', 'models', 'custom-agent-picker'],
    queryFn: async () => [...new Set((await providedModels(undefined, 'responses')).models.map((item) => item.id))],
    enabled: showGatewayModels,
    retry: false,
  });
  const original: Draft = {
    id: creating ? newId : profile!.id,
    name: creating && profile ? `${profile.name}（个人副本）` : profile?.name ?? '',
    model: profile?.model ?? '',
    thinkingLevel: profile?.thinkingLevel,
    systemInstructions: profile?.systemInstructions ?? '',
    baseRevision: profile?.revision ?? 0,
  };
  const values = draft ?? original;
  const readOnly = !creating && profile?.source !== 'mine';
  const [picking, setPicking] = useState(false);
  const selected = values.selections ?? {
    nativeTools: profile?.nativeTools ?? [],
    tools: profile?.tools ?? [],
    toolPolicies: profile?.toolPolicies ?? {},
    skills: profile?.skills ?? {},
    mcpTools: profile?.mcpTools ?? [],
  };
  const dirty = draft !== null && (
    values.id !== original.id ||
    values.name !== original.name ||
    values.model !== original.model ||
    values.thinkingLevel !== original.thinkingLevel ||
    values.systemInstructions !== original.systemInstructions ||
    values.selections !== undefined
  );
  const save = useMutation({
    mutationFn: () => {
      const fields = {
        name: values.name.trim(),
        model: values.model.trim(),
        thinkingLevel: values.thinkingLevel,
        systemInstructions: values.systemInstructions,
        ...(creating ? selected : values.selections),
      };
      if (creating) return createProfile({ id: values.id.trim(), ...fields, ...(profile?.source === 'official' ? { fromPresetId: profile.id } : {}) });
      return publishVersion(values.id, { ...fields, baseRevision: values.baseRevision });
    },
    onSuccess: (saved) => {
      client.setQueryData(profileDetail(saved.id).queryKey, saved);
      void client.invalidateQueries({ queryKey: ['custom-agents'] });
    },
    onError: (err) => {
      if (!creating && err instanceof ApiError && err.status === 409) void client.invalidateQueries({ queryKey: profileDetail(values.id).queryKey });
    },
  });
  const adopt = useMutation({
    mutationFn: (p: Profile) => adoptVersion(p.id, { officialVersion: p.availableVersion!, baseRevision: p.revision }),
    onSuccess: (saved) => {
      client.setQueryData(profileDetail(saved.id).queryKey, saved);
      void client.invalidateQueries({ queryKey: ['custom-agents'] });
    },
  });

  useEffect(() => {
    if (creating && save.isSuccess) void go(profileRoute(save.data.id), { replace: true });
  }, [creating, save.isSuccess, save.data, go]);

  const disabled = readOnly || save.isPending;
  const canPublish = !disabled && (creating || dirty) && !!values.name.trim() && !!values.model.trim() && !!values.systemInstructions.trim();

  function change<K extends keyof Omit<Draft, 'baseRevision'>>(field: K, value: Draft[K]) {
    save.reset();
    setDraft({ ...values, [field]: value });
  }

  return (
    <form
      className="profile-editor-form"
        onSubmit={(e) => {
          e.preventDefault();
          if (!canPublish) return;
          save.mutate(undefined, { onSuccess: () => setDraft(null) });
        }}
      >
        {readOnly && profile?.source === 'official' && profile.availableVersion && profile.availableVersion !== profile.officialVersion ? (
          <div className="card-subtle row-between" style={{ flexShrink: 0 }}>
            <span className="small">发现可用的官方新版本</span>
            <button type="button" className="btn btn-small" disabled={adopt.isPending} onClick={() => adopt.mutate(profile)}>
              {adopt.isPending ? '采用中…' : `采用官方版本 ${profile.availableVersion}`}
            </button>
          </div>
        ) : null}
        {!creating && profile?.source === 'mine' && profile.workerCount === 0 && onOpenWorkers ? (
          <div className="env-inline-helper" style={{ flexShrink: 0 }}>
            <span className="small">
              配置已就绪，尚未分配到任何常驻环境。点击右侧按钮选择环境即可启用运行。
            </span>
            <button type="button" className="btn btn-small" onClick={onOpenWorkers}>
              <Icon name="server" size={13} /> 分配到环境
            </button>
          </div>
        ) : null}
        <ErrorBanner error={adopt.error} />
        <ErrorBanner error={save.error} />
        <div className="profile-editor-workspace">
          <section className="card profile-instructions-card">
            {readOnly ? (
              <>
                <h3 className="row" style={{ flexShrink: 0 }}><Icon name="instructions" size={17} />系统指令</h3>
                <div className="profile-instructions-viewer">{values.systemInstructions}</div>
              </>
            ) : (
              <label className="form-field profile-instructions-field">
                <span className="row"><Icon name="instructions" size={16} />系统指令</span>
                <textarea
                  required
                  className="profile-instructions-textarea"
                  value={values.systemInstructions}
                  disabled={save.isPending}
                  onChange={(e) => change('systemInstructions', e.target.value)}
                />
              </label>
            )}
          </section>

          <aside className="profile-side-rail">
            <section className="card stack" style={{ flexShrink: 0 }}>
              <h3 className="row"><Icon name="settings" size={17} />基本配置</h3>
              {readOnly ? (
                <div className="stack-sm">
                  <Field label="模型"><span className="mono" style={{ overflowWrap: 'anywhere' }}>{values.model}</span></Field>
                  <Field label="思考强度">{values.thinkingLevel ?? 'default'}</Field>
                </div>
              ) : (
                <>
                  <label className="form-field">
                    <span>名称</span>
                    <input required value={values.name} disabled={save.isPending} onChange={(e) => change('name', e.target.value)} />
                  </label>
                  <div className="stack-sm" style={{ gap: 6 }}>
                    <label className="form-field">
                      <span>模型</span>
                      <input required placeholder="例如 openai/gpt-5.3-codex" value={values.model} disabled={save.isPending} onChange={(e) => change('model', e.target.value)} />
                    </label>
                    <div className="row-between">
                      <span className="muted small">支持手动填写或从网关挑选</span>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        disabled={save.isPending}
                        onClick={() => setShowGatewayModels((open) => !open)}
                      >
                        <Icon name="download" size={13} />
                        {showGatewayModels ? '收起候选模型' : '从网关挑选'}
                      </button>
                    </div>
                    {showGatewayModels ? (
                      <div className="card-subtle stack-sm" style={{ padding: '10px 12px' }}>
                        {gatewayModels.isPending ? (
                          <span className="muted small">正在读取网关模型…</span>
                        ) : gatewayModels.isError ? (
                          <span className="muted small">暂无法读取网关模型，请直接手动输入。</span>
                        ) : gatewayModels.data.length === 0 ? (
                          <span className="muted small">当前网关未返回可用模型，请手动输入。</span>
                        ) : (
                          <div className="cap-chip-grid" style={{ maxHeight: 120, overflowY: 'auto' }}>
                            {gatewayModels.data.map((modelId) => (
                              <button
                                key={modelId}
                                type="button"
                                className="btn btn-small mono"
                                onClick={() => {
                                  change('model', modelId);
                                  setShowGatewayModels(false);
                                }}
                              >
                                {modelId}
                              </button>
                            ))}
                          </div>
                        )}
                      </div>
                    ) : null}
                  </div>
                  <div className="form-field">
                    <span className="field-label">思考强度</span>
                    <SelectMenu
                      ariaLabel="思考强度"
                      options={thinkingOptions}
                      value={values.thinkingLevel ?? ''}
                      disabled={save.isPending}
                      onChange={(value) => change('thinkingLevel', levels.find((level) => level === value))}
                    />
                  </div>
                </>
              )}
            </section>

            <section className="card profile-loadout">
              <header className="section-head" style={{ flexShrink: 0 }}>
                <h3 className="row"><Icon name="package" size={17} />所选能力</h3>
                {!readOnly ? (
                  <button type="button" className="btn btn-small" disabled={disabled} onClick={() => setPicking(true)}>
                    <Icon name="plus" size={14} />选择能力
                  </button>
                ) : null}
              </header>
              <div className="profile-loadout-body">
                <SelectionSummary
                  value={readOnly && profile ? profile : selected}
                  onPolicyChange={
                    disabled
                      ? undefined
                      : (name, sourceId, policy) => {
                          if (sourceId) {
                            const mcpTools = selected.mcpTools.map((tool) => tool.sourceId === sourceId && tool.toolName === name ? { ...tool, policy } : tool);
                            change('selections', { ...selected, mcpTools });
                          } else {
                            change('selections', { ...selected, toolPolicies: { ...selected.toolPolicies, [name]: policy } });
                          }
                        }
                  }
                  onRemove={
                    disabled
                      ? undefined
                      : (kind, name, sourceId) => {
                          if (kind === 'nativeTool') {
                            change('selections', { ...selected, nativeTools: selected.nativeTools.filter((item) => item !== name) });
                          } else if (kind === 'skill') {
                            const skills = { ...selected.skills };
                            delete skills[name];
                            change('selections', { ...selected, skills });
                          } else if (kind === 'tool') {
                            const toolPolicies = { ...selected.toolPolicies };
                            delete toolPolicies[name];
                            change('selections', { ...selected, tools: selected.tools.filter((item) => item !== name), toolPolicies });
                          } else if (kind === 'mcp') {
                            change('selections', {
                              ...selected,
                              mcpTools: selected.mcpTools.filter((tool) => tool.sourceId !== sourceId || tool.toolName !== name),
                            });
                          }
                        }
                  }
                />
              </div>
            </section>
          </aside>
        </div>
        {picking ? (
          <CapabilityPicker
            initial={selected}
            onClose={() => setPicking(false)}
            onApply={(selection) => { change('selections', selection); setPicking(false); }}
          />
        ) : null}
        {!readOnly ? (
          <div className="row-between" style={{ flexShrink: 0 }}>
            <div className="muted small" role="status">
              {dirty && !creating
                ? `未发布 · 基于 r${values.baseRevision} · ${profile?.workerCount} 台 Worker`
                : creating && profile
                  ? `源自 ${profile.name} · ${revisionLabel(profile)}`
                  : save.isSuccess && !dirty && save.data.revision === profile?.revision
                    ? `已发布 r${profile.revision}`
                    : null}
            </div>
            <div className="row">
              {dirty ? (
                <button type="button" className="btn btn-ghost" disabled={save.isPending} onClick={() => { setDraft(null); save.reset(); }}>
                  放弃更改
                </button>
              ) : null}
              <button className="btn btn-primary" type="submit" disabled={!canPublish}>
                {save.isPending ? '发布中…' : creating ? '创建并启用' : '发布新版本'}
              </button>
            </div>
          </div>
        ) : null}
      </form>
  );
}

function RevisionHistory({ id, onClose }: { id: string; onClose: () => void }) {
  const list = useQuery(versions(id));
  const [snapshot, setSnapshot] = useState<Profile | null>(null);
  return (
    <Dialog title={snapshot ? `版本快照 · r${snapshot.revision}` : '版本记录'} onDismiss={onClose}>
      {snapshot ? (
        <div className="stack">
          <div>
            <button type="button" className="btn btn-ghost btn-small" onClick={() => setSnapshot(null)}>
              <Icon name="arrow-left" size={14} /> 版本记录
            </button>
          </div>
          <div className="kv-grid">
            <Field label="模型"><span className="mono">{snapshot.model}</span></Field>
            <Field label="思考强度">{snapshot.thinkingLevel ?? 'default'}</Field>
          </div>
          <div className="stack-sm">
            <h3>{snapshot.name} · 系统指令</h3>
            <p className="run-result-body">{snapshot.systemInstructions}</p>
          </div>
          <div className="stack-sm">
            <h3 className="row"><Icon name="package" size={16} />所选能力</h3>
            <SelectionSummary value={snapshot} />
          </div>
        </div>
      ) : (
        <>
          <ErrorBanner error={list.error} />
          {list.isPending ? (
            <Loading />
          ) : list.data?.length ? (
            <ol className="resource-list">
              {list.data.map((p, i, entries) => {
                const prev = entries[i + 1];
                const changes = prev && [
                  p.name !== prev.name && '名称已修改',
                  p.model !== prev.model && `模型：${p.model}`,
                  p.thinkingLevel !== prev.thinkingLevel && `思考强度：${prev.thinkingLevel ?? 'default'} → ${p.thinkingLevel ?? 'default'}`,
                  p.systemInstructions !== prev.systemInstructions && '系统指令已修改',
                ].filter(Boolean).join(' · ');
                return (
                  <li className="resource-row" style={{ padding: 0 }} key={p.revision}>
                    <button
                      type="button"
                      aria-label={`查看 r${p.revision}`}
                      onClick={() => setSnapshot(p)}
                      style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12, width: '100%', padding: '12px 16px', border: 0, background: 'transparent', textAlign: 'left' }}
                    >
                      <span className="row" style={{ minWidth: 0 }}>
                        <span className="chip mono">r{p.revision}</span>
                        <strong>{p.name}</strong>
                        <small className="muted">{changes || p.model}</small>
                      </span>
                      <Icon name="arrow-right" size={15} />
                    </button>
                  </li>
                );
              })}
            </ol>
          ) : list.isSuccess ? (
            <p className="muted small">尚无发布记录</p>
          ) : null}
        </>
      )}
    </Dialog>
  );
}
