import { useEffect, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate } from 'react-router-dom';
import type { GatewayProtocol, Schemas } from '../../api/client';
import { withNetworkGuard } from '../../api/client';
import { createProfile, deleteProfile, getProfile, listProfiles, updateProfile } from './catalog/api';
import {
  providedBindings as gatewayProtocolUpstreams,
  providedBindings as gatewayUpstreams,
  providedModels as listUpstreamModels,
} from './provided-models';
import {
  DEFAULT_CONTEXT_WINDOW,
  DEFAULT_REASONING_LEVELS,
  formatContextWindow,
  entriesOf,
  modelRowsFromData,
  newModelEntryRow,
  rowsToData,
  sortReasoningLevels,
  validateModelRows,
  type ModelEntryRow,
} from './catalog-model';
import {
  ActionButton,
  EmptyState,
  ErrorBanner,
  FeedbackBanner,
  FormField,
  Icon,
  Loading,
  PageHeader,
  PageShell,
  SearchInput,
  SectionCard,
  SelectMenu,
  useToast,
  useUnsavedChanges,
} from '../../shared/ui';
import { ActivateDialog } from './CatalogActivateDialog';
import { AGENT_CONFIG_PATHS, AgentConfigTabs } from './AgentConfigTabs';
import { PROTOCOLS, PROTOCOL_LABEL } from '../../shared/protocols';

type CatalogProfile = Schemas['CatalogProfile'];

const KEY = {
  profiles: ['catalog', 'profiles', 'codex'] as const,
  profile: (id: string) => ['catalog', 'profile', id] as const,
  upstreams: ['provided', 'bindings', 'responses'] as const,
  protocolUpstreams: (protocol: GatewayProtocol) => ['provided', 'bindings', protocol] as const,
  upstreamModels: (alias: string, protocol: GatewayProtocol) =>
    ['provided', 'models', alias, protocol, 'catalog-options'] as const,
};

/** codex 框架 data 为 entries 容器；其它框架为任意对象（形状规则见 ../catalog.ts）。 */
function entryCount(profile: CatalogProfile): number | string {
  const entries = entriesOf(profile.data);
  return entries === null ? '—' : entries.length;
}

export default function Catalog() {
  const queryClient = useQueryClient();
  const go = useNavigate();
  const toast = useToast();
  const [keyword, setKeyword] = useState('');
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [activating, setActivating] = useState<CatalogProfile | null>(null);

  async function handleDeleteProfile(profile: CatalogProfile) {
    setDeletingId(profile.id);
    setDeleteError(null);
    try {
      // 204 成功；被容器引用时 409（契约：引用时拒绝删除）——ErrorBanner 呈现后端 message
      await withNetworkGuard(() => deleteProfile(profile.id));
      toast.success('模型目录已删除');
      void queryClient.invalidateQueries({ queryKey: KEY.profiles });
    } catch (err) {
      setDeleteError(err);
    } finally {
      setDeletingId(null);
    }
  }

  const profilesQuery = useQuery({
    queryKey: KEY.profiles,
    queryFn: async () =>
      (await withNetworkGuard(listProfiles)).items.filter((profile) => profile.framework === 'codex'),
  });
  const upstreamsQuery = useQuery({
    queryKey: KEY.upstreams,
    queryFn: () => withNetworkGuard(gatewayUpstreams),
    staleTime: 15_000,
    enabled: activating !== null,
  });

  const profiles = profilesQuery.data ?? [];
  const needle = keyword.trim().toLowerCase();
  const visible =
    needle === ''
      ? profiles
      : profiles.filter((profile) => `${profile.name} ${profile.id}`.toLowerCase().includes(needle));
  const activeAlias = upstreamsQuery.data?.activeAlias ?? null;

  return (
    <PageShell>
      <PageHeader
        title="原生 Agent 配置"
        actions={
          <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.codexNew)}>
            <Icon name="plus" size={15} /> 新建目录
          </button>
        }
      />
      <AgentConfigTabs active="codex" />

      <div className="page-toolbar">
        <SearchInput
          value={keyword}
          onChange={setKeyword}
          placeholder="搜索名称或 ID"
          ariaLabel="搜索模型目录"
        />
        <button
          type="button"
          className="btn btn-ghost btn-icon-only btn-refresh"
          aria-label="刷新模型目录"
          title="刷新模型目录"
          onClick={() => void profilesQuery.refetch()}
          disabled={profilesQuery.isFetching}
        >
          <Icon name="refresh" size={14} className={profilesQuery.isFetching ? 'spin' : undefined} />
        </button>
      </div>

      <ErrorBanner error={profilesQuery.error} />
      <ErrorBanner error={deleteError} />

      {profilesQuery.isPending ? (
        <Loading label="读取模型目录…" />
      ) : profilesQuery.isError && !profilesQuery.data ? null : visible.length === 0 ? (
        <EmptyState icon={profiles.length === 0 ? 'settings' : 'search'}>
          <h3>{profiles.length === 0 ? '暂无模型目录' : '没有匹配的目录'}</h3>
          {profiles.length > 0 ? (
            <button type="button" className="btn" onClick={() => setKeyword('')}>
              清空搜索
            </button>
          ) : null}
        </EmptyState>
      ) : (
        <div className="table-wrap">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>关联上游</th>
                <th>模型</th>
                <th>更新时间</th>
                <th className="col-actions" aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((profile) => (
                <tr key={profile.id}>
                  <td>
                    <button
                      type="button"
                      className="table-primary-btn"
                      onClick={() => go(AGENT_CONFIG_PATHS.codexProfile(profile.id))}
                    >
                      <span className="table-primary-title" style={{ fontWeight: 'var(--weight-medium)' }}>
                        {profile.name}
                      </span>
                      <span className="mono muted small">{profile.id}</span>
                    </button>
                  </td>
                  <td>
                    {profile.upstreamAlias == null ? (
                      <span className="muted">—</span>
                    ) : (
                      <span className="chip mono">{profile.upstreamAlias}</span>
                    )}
                  </td>
                  <td>{entryCount(profile)}</td>
                  <td className="muted small">
                    {profile.updatedAt && !Number.isNaN(Date.parse(profile.updatedAt))
                      ? new Date(profile.updatedAt).toLocaleString()
                      : '—'}
                  </td>
                  <td className="col-actions">
                    <div className="table-actions">
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => setActivating(profile)}
                      >
                        <Icon name="upload" size={14} /> 应用
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => go(AGENT_CONFIG_PATHS.codexProfile(profile.id))}
                      >
                        <Icon name="edit" size={14} /> 编辑
                      </button>
                      <ActionButton
                        label="删除"
                        busyLabel="删除中…"
                        icon="trash"
                        tone="danger"
                        title={`删除目录 ${profile.name}`}
                        ariaLabel={`删除目录 ${profile.name}`}
                        busy={deletingId === profile.id}
                        disabled={deletingId !== null && deletingId !== profile.id}
                        onClick={() => void handleDeleteProfile(profile)}
                      />
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {activating !== null ? (
        <ActivateDialog
          profile={activating}
          activeAlias={activeAlias}
          onCancel={() => setActivating(null)}
        />
      ) : null}
    </PageShell>
  );
}

export function CatalogProfileEditor({ id }: { id: string }) {
  const isNew = id === 'new';
  const queryClient = useQueryClient();
  const go = useNavigate();
  const toast = useToast();
  const [injecting, setInjecting] = useState(false);

  const detailQuery = useQuery({
    queryKey: KEY.profile(id),
    queryFn: () => withNetworkGuard(() => getProfile(id)),
    enabled: !isNew,
  });
  const upstreamsQuery = useQuery({
    queryKey: KEY.upstreams,
    queryFn: () => withNetworkGuard(gatewayUpstreams),
    staleTime: 15_000,
  });

  const profile = detailQuery.data ?? null;
  const aliasOptions =
    upstreamsQuery.data !== undefined
      ? upstreamsQuery.data.groups.map((group) => group.alias)
      : upstreamsQuery.isError
        ? null
        : undefined;

  return (
    <PageShell>
      {!isNew && profile === null ? (
        <Link to={AGENT_CONFIG_PATHS.codexList} className="page-back">
          <Icon name="arrow-left" size={14} /> Codex
        </Link>
      ) : null}

      {!isNew && detailQuery.isPending ? <Loading label="读取模型目录…" /> : null}
      {!isNew && detailQuery.error !== null ? <ErrorBanner error={detailQuery.error} /> : null}
      {!isNew && !detailQuery.isPending && detailQuery.error === null && profile === null ? (
        <EmptyState icon="search">
          <h3>找不到这个目录</h3>
          <p>目录可能已被删除，请返回列表查看。</p>
          <button type="button" className="btn" onClick={() => go(AGENT_CONFIG_PATHS.codexList)}>
            返回列表
          </button>
        </EmptyState>
      ) : null}

      {isNew || profile !== null ? (
        <ProfileForm
          key={isNew ? 'new' : profile?.id}
          isNew={isNew}
          profile={profile}
          aliasOptions={aliasOptions}
          onApply={() => setInjecting(true)}
          onSaved={async (saved, message) => {
            queryClient.setQueryData(KEY.profile(saved.id), saved);
            toast.success(message);
            await queryClient.invalidateQueries({ queryKey: KEY.profiles });
            go(AGENT_CONFIG_PATHS.codexList);
          }}
        />
      ) : null}

      {injecting && profile !== null ? (
        <ActivateDialog
          profile={profile}
          activeAlias={upstreamsQuery.data?.activeAlias ?? null}
          onCancel={() => setInjecting(false)}
        />
      ) : null}
    </PageShell>
  );
}

function ProfileForm({
  isNew,
  profile,
  aliasOptions,
  onSaved,
  onApply,
}: {
  isNew: boolean;
  profile: CatalogProfile | null;
  /** 预置上游组别名；undefined = 读取中，null = 读取失败。 */
  aliasOptions: string[] | null | undefined;
  onSaved: (saved: CatalogProfile, message: string) => Promise<void>;
  onApply: () => void;
}) {
  const [id, setId] = useState(profile?.id ?? '');
  const [name, setName] = useState(profile?.name ?? '');
  const [alias, setAlias] = useState(profile?.upstreamAlias ?? '');
  const [rows, setRows] = useState<ModelEntryRow[]>(
    () => modelRowsFromData(profile?.data ?? null) ?? [newModelEntryRow()],
  );
  const [previewOpen, setPreviewOpen] = useState(false);
  const [dirty, setDirty] = useState(isNew);
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  const unsavedChanges = useUnsavedChanges(dirty && !busy);

  function updateRow(index: number, patch: Partial<ModelEntryRow>) {
    setRows((current) =>
      current.map((row, rowIndex) => {
        if (rowIndex !== index) return row;
        const next = { ...row, ...patch };
        if (patch.model !== undefined && (row.displayName.trim() === '' || row.displayName === row.model)) {
          next.displayName = patch.model;
        }
        if (
          patch.reasoningLevels !== undefined &&
          next.defaultReasoning !== '' &&
          !patch.reasoningLevels.includes(next.defaultReasoning)
        ) {
          next.defaultReasoning = patch.reasoningLevels.includes('high')
            ? 'high'
            : (patch.reasoningLevels[0] ?? '');
        }
        return next;
      }),
    );
    setDirty(true);
  }

  function addRow(seed?: Partial<Omit<ModelEntryRow, 'key'>>) {
    setRows((current) => {
      const row = newModelEntryRow(seed);
      const blank =
        seed === undefined
          ? -1
          : current.findIndex(
              (item) =>
                item.model === '' &&
                item.displayName === '' &&
                item.contextWindow === formatContextWindow(String(DEFAULT_CONTEXT_WINDOW)) &&
                item.defaultReasoning === 'high' &&
                item.reasoningLevels.join(',') === DEFAULT_REASONING_LEVELS.join(','),
            );
      return blank === -1 ? [...current, row] : current.map((item, index) => (index === blank ? row : item));
    });
    setDirty(true);
  }

  function removeRow(index: number) {
    setRows((current) => current.filter((_, rowIndex) => rowIndex !== index));
    setDirty(true);
  }

  function discard() {
    setId(profile?.id ?? '');
    setName(profile?.name ?? '');
    setAlias(profile?.upstreamAlias ?? '');
    setRows(modelRowsFromData(profile?.data ?? null) ?? [newModelEntryRow()]);
    setFormError(null);
    setError(null);
    setDirty(isNew);
  }

  async function save() {
    if (busyRef.current) return;
    setFormError(null);
    setError(null);
    const cleanName = name.trim();
    const cleanId = id.trim();
    if (cleanName === '') {
      setFormError('名称必填。');
      return;
    }
    if (isNew && cleanId === '') {
      setFormError('ID 必填。');
      return;
    }
    const result = validateModelRows(rows);
    const data = result.data;
    if (data === null) {
      setFormError(result.error ?? '模型条目无效。');
      return;
    }
    const cleanAlias = alias.trim();
    const aliasPayload = cleanAlias === '' ? null : cleanAlias;

    busyRef.current = true;
    setBusy(true);
    try {
      const saved = isNew
        ? await withNetworkGuard(() =>
            createProfile({
              id: cleanId,
              framework: 'codex',
              name: cleanName,
              data,
              upstreamAlias: aliasPayload,
            }),
          )
        : await withNetworkGuard(() =>
            updateProfile(id, {
              framework: 'codex',
              name: cleanName,
              data,
              upstreamAlias: aliasPayload,
            }),
          );
      setDirty(false);
      await onSaved(saved, isNew ? '目录已创建' : '目录已保存');
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  return (
    <>
      {unsavedChanges}
      <fieldset
        className="stack"
        disabled={busy}
        style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
      >
        <PageHeader
          backTo={AGENT_CONFIG_PATHS.codexList}
          backLabel="Codex"
          title={isNew ? '新建模型目录' : (profile?.name ?? '模型目录')}
          subtitle={!isNew ? <span className="mono">{id}</span> : undefined}
          actions={
            <>
              {!isNew ? (
                <button type="button" className="btn btn-ghost" onClick={onApply} disabled={busy || dirty}>
                  应用到环境
                </button>
              ) : null}
              {!isNew && dirty ? (
                <button type="button" className="btn btn-ghost" onClick={discard} disabled={busy}>
                  放弃更改
                </button>
              ) : null}
              <button
                type="button"
                className="btn btn-primary"
                onClick={() => void save()}
                disabled={busy || !dirty}
              >
                {busy ? '保存中…' : isNew ? '创建配置' : '保存更改'}
              </button>
            </>
          }
        />

        <SectionCard compact>
          <div className="kv-grid">
            <label className="form-field">
              <span className="form-label-row">名称</span>
              <input
                className="input"
                value={name}
                onChange={(event) => {
                  setName(event.target.value);
                  setDirty(true);
                }}
                autoFocus
              />
            </label>
            <label className="form-field">
              <span className="form-label-row">ID{isNew ? '' : '（不可修改）'}</span>
              <input
                className="input mono"
                value={id}
                onChange={(event) => {
                  setId(event.target.value);
                  setDirty(true);
                }}
                disabled={!isNew}
                autoComplete="off"
              />
            </label>
            <FormField
              label="关联上游"
              hint={
                aliasOptions === undefined
                  ? '读取预置组…'
                  : aliasOptions === null
                    ? '预置组读取失败；保留当前绑定，保存不受影响。'
                    : aliasOptions.length === 0
                      ? '还没有预置上游组。'
                      : '绑定只存别名，凭据在网关 Secret。'
              }
            >
              <SelectMenu
                ariaLabel="关联上游"
                value={alias}
                onChange={(value) => {
                  setAlias(value);
                  setDirty(true);
                }}
                placeholder="未关联"
                disabled={busy || aliasOptions === null}
                options={[
                  { value: '', label: '未关联', note: '不绑定预置组' },
                  ...(aliasOptions ?? []).map((option) => ({ value: option, label: option })),
                  ...(alias !== '' && !(aliasOptions ?? []).includes(alias)
                    ? [{ value: alias, label: alias, note: '当前绑定（不在列表中）' }]
                    : []),
                ]}
              />
            </FormField>
          </div>
        </SectionCard>

        <ModelRowsEditor
          rows={rows}
          disabled={busy}
          alias={alias.trim() === '' ? null : alias.trim()}
          onUpdate={updateRow}
          onAdd={addRow}
          onRemove={removeRow}
        />

        <details
          className="disclosure"
          onToggle={(event) => setPreviewOpen(event.currentTarget.open)}
        >
          <summary className="disclosure-trigger">data JSON</summary>
          {previewOpen ? (
            <div className="disclosure-content">
              <pre className="code-block">{JSON.stringify(rowsToData(rows), null, 2)}</pre>
            </div>
          ) : null}
        </details>

        {formError !== null ? <FeedbackBanner tone="danger">{formError}</FeedbackBanner> : null}
        <ErrorBanner error={error} />
      </fieldset>
    </>
  );
}

function ReasoningInput({
  value,
  onChange,
  onEdit,
}: {
  value: string[];
  onChange: (value: string[]) => void;
  onEdit: () => void;
}) {
  const [draft, setDraft] = useState('');
  function commit() {
    const level = draft.trim();
    if (level !== '' && !value.includes(level)) onChange(sortReasoningLevels([...value, level]));
    setDraft('');
  }
  return (
    <div
      className="row"
      style={{
        minHeight: 'var(--control-md)',
        padding: '4px 8px',
        gap: 6,
        borderRadius: 'var(--radius-md)',
        border: '1px solid var(--border-control)',
        background: 'var(--bg-elevated)',
        boxShadow: 'var(--shadow-control)',
      }}
    >
      {value.map((level, index) => (
        <span className="chip reasoning-token" key={`${level}-${index}`}>
          {level}
          <button
            type="button"
            aria-label={`移除思考等级 ${level}`}
            style={{ display: 'inline-flex', border: 0, background: 'none', padding: 0, color: 'var(--ink-muted)' }}
            onClick={() => onChange(value.filter((item) => item !== level))}
          >
            <Icon name="x" size={11} />
          </button>
        </span>
      ))}
      <input
        aria-label="思考等级"
        value={draft}
        style={{
          flex: 1,
          minWidth: 100,
          minHeight: 24,
          padding: '2px 0',
          border: 0,
          background: 'transparent',
          boxShadow: 'none',
          outline: 'none',
          fontSize: 'var(--text-sm)',
        }}
        onChange={(event) => {
          setDraft(event.target.value);
          onEdit();
        }}
        onBlur={commit}
        onKeyDown={(event) => {
          if (event.key === 'Enter' && !event.nativeEvent.isComposing) {
            event.preventDefault();
            commit();
          }
        }}
      />
    </div>
  );
}

function ModelRowsEditor({
  rows,
  alias,
  disabled,
  onUpdate,
  onAdd,
  onRemove,
}: {
  rows: ModelEntryRow[];
  /** profile 关联的预置上游组：导入名单默认取它，null = 协议默认槽。 */
  alias: string | null;
  disabled: boolean;
  onUpdate: (index: number, patch: Partial<ModelEntryRow>) => void;
  onAdd: (seed?: Partial<Omit<ModelEntryRow, 'key'>>) => void;
  onRemove: (index: number) => void;
}) {
  const [protocol, setProtocol] = useState<GatewayProtocol>('responses');
  const [group, setGroup] = useState(alias ?? '');
  const [source, setSource] = useState<{ alias: string; protocol: GatewayProtocol } | null>(null);
  useEffect(() => {
    setGroup(alias ?? '');
    setSource(null);
  }, [alias]);

  const protocolUpstreams = useQuery({
    queryKey: KEY.protocolUpstreams(protocol),
    queryFn: () => withNetworkGuard(() => gatewayProtocolUpstreams(protocol)),
    staleTime: 15_000,
  });
  const modelsQuery = useQuery({
    queryKey: KEY.upstreamModels(source?.alias ?? '', source?.protocol ?? 'responses'),
    queryFn: async () => {
      const result = await withNetworkGuard(() =>
        listUpstreamModels(source?.alias || undefined, source?.protocol),
      );
      return [...new Set(result.models.map((model) => model.id))];
    },
    enabled: source !== null,
  });

  const modelIds = source === null ? [] : (modelsQuery.data ?? []);
  const groupOptions = [
    {
      value: '',
      label: protocolUpstreams.data?.activeAlias
        ? `协议默认槽（${protocolUpstreams.data.activeAlias}）`
        : '协议默认槽',
    },
    ...(protocolUpstreams.data?.groups ?? []).map((entry) => ({ value: entry.alias, label: entry.alias })),
    ...(group !== '' && !(protocolUpstreams.data?.groups ?? []).some((entry) => entry.alias === group)
      ? [{ value: group, label: group, note: '不在该协议列表' }]
      : []),
  ];

  return (
    <SectionCard
      title="模型映射"
      actions={
        <button type="button" className="btn btn-small" onClick={() => onAdd()}>
          <Icon name="plus" size={14} /> 添加模型
        </button>
      }
    >
      <div className="stack">
        {rows.length === 0 ? (
          <p className="muted small">暂无条目，请添加模型。</p>
        ) : (
          <div className="stack-sm">
            {rows.map((row, index) => (
              <section
                className="card-subtle stack-sm"
                key={row.key}
                aria-label={`模型映射 ${index + 1}`}
              >
                <div className="catalog-model-row" style={{ padding: 0, borderBottom: 0 }}>
                  <label className="form-field">
                    <span className="field-label">菜单显示名</span>
                    <input
                      className="input"
                      aria-label="菜单显示名"
                      value={row.displayName}
                      onChange={(event) => onUpdate(index, { displayName: event.target.value })}
                    />
                  </label>
                  <label className="form-field">
                    <span className="field-label">实际请求模型</span>
                    <input
                      className="input mono"
                      aria-label="实际请求模型"
                      value={row.model}
                      onChange={(event) => onUpdate(index, { model: event.target.value })}
                    />
                  </label>
                  <label className="form-field">
                    <span className="field-label">上下文窗口</span>
                    <input
                      className="input"
                      aria-label="上下文窗口"
                      value={row.contextWindow}
                      onChange={(event) => onUpdate(index, { contextWindow: event.target.value })}
                    />
                  </label>
                  <label className="checkbox-row" style={{ alignSelf: 'end', height: 'var(--control-md)' }}>
                    <input
                      type="checkbox"
                      checked={row.supportsImages}
                      disabled={disabled}
                      onChange={(event) => onUpdate(index, { supportsImages: event.target.checked })}
                    />
                    支持图片输入
                  </label>
                  <button
                    type="button"
                    className="btn btn-danger-ghost btn-small"
                    style={{ alignSelf: 'end', height: 'var(--control-md)' }}
                    onClick={() => onRemove(index)}
                    aria-label={`删除模型 ${row.model || '空白条目'}`}
                  >
                    <Icon name="trash" size={14} /> 删除模型
                  </button>
                </div>
                <div className="kv-grid">
                  <div className="stack-sm" style={{ gap: 6 }}>
                    <span className="field-label">思考等级声明</span>
                    <ReasoningInput
                      value={row.reasoningLevels}
                      onChange={(reasoningLevels) => onUpdate(index, { reasoningLevels })}
                      onEdit={() => onUpdate(index, {})}
                    />
                  </div>
                  <FormField label="默认思考等级">
                    <SelectMenu
                      ariaLabel="默认思考等级"
                      value={row.defaultReasoning}
                      disabled={disabled}
                      onChange={(value) => onUpdate(index, { defaultReasoning: value })}
                      options={[
                        { value: '', label: '未设置' },
                        ...row.reasoningLevels.map((level) => ({ value: level, label: level })),
                      ]}
                    />
                  </FormField>
                </div>
              </section>
            ))}
          </div>
        )}

        <details className="disclosure">
          <summary className="disclosure-trigger">导入上游模型</summary>
          <div className="disclosure-content stack-sm">
            <div className="row">
              <SelectMenu
                ariaLabel="上游协议"
                disabled={disabled}
                value={protocol}
                onChange={(value) => {
                  const next = PROTOCOLS.find((item) => item === value);
                  if (next !== undefined) {
                    setProtocol(next);
                    setSource(null);
                  }
                }}
                options={PROTOCOLS.map((item) => ({ value: item, label: PROTOCOL_LABEL[item] }))}
              />
              <SelectMenu
                ariaLabel="上游来源"
                disabled={disabled}
                value={group}
                onChange={(value) => {
                  setGroup(value);
                  setSource(null);
                }}
                options={groupOptions}
                searchable
              />
              <button
                type="button"
                className="btn btn-small"
                disabled={modelsQuery.isFetching}
                onClick={() => setSource({ alias: group, protocol })}
              >
                <Icon name="download" size={14} /> {modelsQuery.isFetching ? '读取中…' : '拉取名单'}
              </button>
            </div>
            <ErrorBanner error={protocolUpstreams.error} />
            <ErrorBanner error={modelsQuery.error} />
            {modelIds.length > 0 ? (
              <div className="cap-chip-grid config-chips" style={{ maxHeight: 200, overflowY: 'auto' }}>
                {modelIds.map((model) => {
                  const added = rows.some((row) => row.model.trim() === model);
                  return (
                    <button
                      key={model}
                      type="button"
                      className={`btn btn-small mono${added ? ' btn-ghost' : ''}`}
                      disabled={added}
                      title={added ? '已添加' : `添加 ${model}`}
                      onClick={() => onAdd({ displayName: model, model })}
                    >
                      {added ? <Icon name="check" size={12} /> : <Icon name="plus" size={12} />}
                      {model}
                    </button>
                  );
                })}
              </div>
            ) : null}
            {source !== null &&
            !modelsQuery.isFetching &&
            modelsQuery.data !== undefined &&
            modelIds.length === 0 ? (
              <p className="muted small">名单为空。</p>
            ) : null}
          </div>
        </details>
      </div>
    </SectionCard>
  );
}
