import { useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { GatewayProtocol, Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import {
  createProfile,
  deleteProfile,
  gatewayConfig,
  gatewayProtocolUpstreams,
  gatewayUpstreams,
  getProfile,
  listProfiles,
  listUpstreamModels,
  updateProfile,
} from '../api/endpoints';
import {
  REASONING_LEVEL_OPTIONS,
  entriesOf,
  modelRowsFromData,
  newModelEntryRow,
  rowsToData,
  sortReasoningLevels,
  validateModelRows,
  type ModelEntryRow,
} from '../catalog';
import {
  Dialog,
  EmptyState,
  ErrorBanner,
  Icon,
  InfoBanner,
  Loading,
  SelectMenu,
  useUnsavedChanges,
} from '../ui';
import { useNavigate } from 'react-router-dom';
import { ActivateDialog } from './CatalogActivateDialog';
import { AGENT_CONFIG_PATHS, AgentConfigTabs } from './AgentConfigTabs';
import './config-pages.css';

type CatalogProfile = Schemas['CatalogProfile'];

const KEY = {
  profiles: ['catalog', 'profiles', 'codex'] as const,
  profile: (id: string) => ['catalog', 'profile', id] as const,
  gatewayConfig: ['gateway', 'config'] as const,
  upstreams: ['gateway', 'upstreams'] as const,
  protocolUpstreams: (protocol: GatewayProtocol) => ['gateway', 'upstreams', protocol] as const,
  upstreamModels: (alias: string, protocol: GatewayProtocol) =>
    ['gateway', 'upstream-models', alias, protocol] as const,
};

const PROTOCOLS: GatewayProtocol[] = ['responses', 'chat', 'messages'];
const PROTOCOL_LABEL: Record<GatewayProtocol, string> = {
  responses: 'Responses',
  chat: 'Chat Completions',
  messages: 'Messages',
};

// 编辑页保存成功后的跨页提示（一次性）：编辑页跳转前写入，列表页挂载时消费。
let pendingNotice: string | null = null;

/** codex 框架 data 为 entries 容器；其它框架为任意对象（形状规则见 ../catalog.ts）。 */
function entryCount(profile: CatalogProfile): number | string {
  const entries = entriesOf(profile.data);
  return entries === null ? '—' : entries.length;
}

export default function Catalog() {
  const queryClient = useQueryClient();
  const go = useNavigate();
  const [keyword, setKeyword] = useState('');
  const [notice, setNotice] = useState<string | null>(() => {
    const carried = pendingNotice;
    pendingNotice = null;
    return carried;
  });
  const [deleting, setDeleting] = useState<CatalogProfile | null>(null);
  const [activating, setActivating] = useState<CatalogProfile | null>(null);

  const profilesQuery = useQuery({
    queryKey: KEY.profiles,
    queryFn: async () =>
      (await withNetworkGuard(listProfiles)).items.filter((profile) => profile.framework === 'codex'),
  });
  const gatewayQuery = useQuery({
    queryKey: KEY.gatewayConfig,
    queryFn: () => withNetworkGuard(gatewayConfig),
    staleTime: 15_000,
    enabled: activating !== null,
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
    <div className="page">
      <div className="page-head">
        <div>
          <h2>Agent 配置</h2>
        </div>
        {profiles.length > 0 || !profilesQuery.isSuccess ? (
          <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.codexNew)}>
            <Icon name="plus" size={15} /> 新建目录
          </button>
        ) : null}
      </div>
      <AgentConfigTabs active="codex" />

      <div className="toolbar">
        <label className="search-field">
          <Icon name="search" size={15} />
          <input
            value={keyword}
            onChange={(event) => setKeyword(event.target.value)}
            placeholder="搜索名称或 ID"
            aria-label="搜索模型目录"
          />
        </label>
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
      {notice !== null ? <InfoBanner title={notice} /> : null}

      {profilesQuery.isPending ? (
        <Loading label="读取模型目录…" />
      ) : profilesQuery.isError && !profilesQuery.data ? null : visible.length === 0 ? (
        <EmptyState icon={profiles.length === 0 ? 'code' : 'search'}>
          <strong>{profiles.length === 0 ? '暂无模型目录' : '没有匹配的目录'}</strong>
          <p>
            {profiles.length === 0 ? '集中管理 Codex 可用的模型，按需应用到环境。' : '试试其他名称或 ID，找到需要的目录。'}
          </p>
          {profiles.length === 0 ? (
            <button type="button" className="btn btn-primary" onClick={() => go(AGENT_CONFIG_PATHS.codexNew)}>
              <Icon name="plus" /> 新建目录
            </button>
          ) : (
            <button type="button" className="btn" onClick={() => setKeyword('')}>
              清空搜索
            </button>
          )}
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th>名称</th>
                <th>关联上游</th>
                <th>模型</th>
                <th>更新时间</th>
                <th aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {visible.map((profile) => (
                <tr key={profile.id}>
                  <td>
                    <button
                      type="button"
                      className="config-name"
                      onClick={() => go(AGENT_CONFIG_PATHS.codexProfile(profile.id))}
                    >
                      <span className="resource-name">{profile.name}</span>
                      <span className="resource-id mono">{profile.id}</span>
                    </button>
                  </td>
                  <td>
                    {profile.upstreamAlias == null ? (
                      <span className="muted">—</span>
                    ) : (
                      <>
                        <span className="mono">{profile.upstreamAlias}</span>
                      </>
                    )}
                  </td>
                  <td>{entryCount(profile)}</td>
                  <td className="muted">{new Date(profile.updatedAt).toLocaleString()}</td>
                  <td className="table-actions">
                    <div className="row">
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => go(AGENT_CONFIG_PATHS.codexProfile(profile.id))}
                      >
                        编辑
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small"
                        onClick={() => setActivating(profile)}
                      >
                        应用
                      </button>
                      <button
                        type="button"
                        className="btn btn-ghost btn-small config-danger"
                        title={`删除目录 ${profile.name}`}
                        aria-label={`删除目录 ${profile.name}`}
                        onClick={() => setDeleting(profile)}
                      >
                        <Icon name="trash" size={14} />
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {visible.length > 0 ? (
        <p className="list-summary">
          本页 {visible.length} 个模型目录{needle ? ` · 共 ${profiles.length} 个` : ''}
        </p>
      ) : null}

      {deleting !== null ? (
        <DeleteProfileDialog
          profile={deleting}
          onCancel={() => setDeleting(null)}
          onDone={(message) => {
            setDeleting(null);
            setNotice(message);
            void queryClient.invalidateQueries({ queryKey: KEY.profiles });
          }}
        />
      ) : null}
      {activating !== null ? (
        <ActivateDialog
          profile={activating}
          upstream={gatewayQuery.data?.upstreamBaseURL ?? null}
          upstreamFailed={gatewayQuery.isError}
          activeAlias={activeAlias}
          onCancel={() => setActivating(null)}
        />
      ) : null}
    </div>
  );
}

export function CatalogProfileEditor({ id }: { id: string }) {
  const isNew = id === 'new';
  const queryClient = useQueryClient();
  const go = useNavigate();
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
  const gatewayQuery = useQuery({
    queryKey: KEY.gatewayConfig,
    queryFn: () => withNetworkGuard(gatewayConfig),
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
    <div className="page">
      <button type="button" className="back-link" onClick={() => go(AGENT_CONFIG_PATHS.codexList)}>
        <Icon name="arrow-left" size={15} /> Codex
      </button>
      <div className="page-head">
        <div>
          <h2>{isNew ? '新建模型目录' : (profile?.name ?? '模型目录')}</h2>
          {!isNew ? (
            <p className="muted">
              <span>{id}</span>
            </p>
          ) : null}
        </div>
        {!isNew && profile !== null ? (
          <button type="button" className="btn btn-ghost" onClick={() => setInjecting(true)}>
            <Icon name="power" size={14} /> 应用到环境
          </button>
        ) : null}
      </div>

      {!isNew && detailQuery.isPending ? <Loading label="读取模型目录…" /> : null}
      {!isNew && detailQuery.error !== null ? <ErrorBanner error={detailQuery.error} /> : null}
      {!isNew && !detailQuery.isPending && detailQuery.error === null && profile === null ? (
        <EmptyState icon="search">
          <strong>找不到这个目录</strong>
          <p>目录可能已被删除，请返回列表查看。</p>
          <button type="button" className="btn" onClick={() => go(AGENT_CONFIG_PATHS.codexList)}>
            返回列表
          </button>
        </EmptyState>
      ) : null}

      {(isNew || profile !== null) && detailQuery.error === null ? (
        <ProfileForm
          key={isNew ? 'new' : profile?.id}
          isNew={isNew}
          profile={profile}
          aliasOptions={aliasOptions}
          onSaved={async (message) => {
            pendingNotice = message;
            await queryClient.invalidateQueries({ queryKey: KEY.profiles });
            go(AGENT_CONFIG_PATHS.codexList);
          }}
        />
      ) : null}

      {injecting && profile !== null ? (
        <ActivateDialog
          profile={profile}
          upstream={gatewayQuery.data?.upstreamBaseURL ?? null}
          upstreamFailed={gatewayQuery.isError}
          activeAlias={upstreamsQuery.data?.activeAlias ?? null}
          onCancel={() => setInjecting(false)}
        />
      ) : null}
    </div>
  );
}

function ProfileForm({
  isNew,
  profile,
  aliasOptions,
  onSaved,
}: {
  isNew: boolean;
  profile: CatalogProfile | null;
  /** 预置上游组别名；undefined = 读取中，null = 读取失败。 */
  aliasOptions: string[] | null | undefined;
  onSaved: (message: string) => Promise<void>;
}) {
  const [id, setId] = useState(profile?.id ?? '');
  const [name, setName] = useState(profile?.name ?? '');
  const [alias, setAlias] = useState(profile?.upstreamAlias ?? '');
  const [rows, setRows] = useState<ModelEntryRow[]>(
    () => modelRowsFromData(profile?.data ?? null) ?? [newModelEntryRow()],
  );
  const [dirty, setDirty] = useState(isNew);
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  useUnsavedChanges(dirty && !busy);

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
    setRows((current) => [...current, newModelEntryRow(seed)]);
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
      if (isNew) {
        await withNetworkGuard(() =>
          createProfile({
            id: cleanId,
            framework: 'codex',
            name: cleanName,
            data,
            upstreamAlias: aliasPayload,
          }),
        );
      } else if (profile !== null) {
        await withNetworkGuard(() =>
          updateProfile(profile.id, {
            framework: 'codex',
            name: cleanName,
            data,
            upstreamAlias: aliasPayload,
          }),
        );
      }
      setDirty(false);
      await onSaved(isNew ? '目录已创建' : '目录已保存');
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  return (
    <>
      <div className="form-grid">
        <label className="form-field">
          <span>名称</span>
          <input
            value={name}
            onChange={(event) => {
              setName(event.target.value);
              setDirty(true);
            }}
            placeholder="展示名"
            autoFocus
          />
        </label>
        <label className="form-field">
          <span>ID{isNew ? '' : '（不可修改）'}</span>
          <input
            className="mono"
            value={id}
            onChange={(event) => {
              setId(event.target.value);
              setDirty(true);
            }}
            disabled={!isNew}
            placeholder="如 codex-default"
            autoComplete="off"
          />
        </label>
        <div className="form-field">
          <span>关联上游</span>
          <SelectMenu
            ariaLabel="关联上游"
            value={alias}
            onChange={(value) => {
              setAlias(value);
              setDirty(true);
            }}
            placeholder="未关联"
            disabled={aliasOptions === null}
            options={[
              { value: '', label: '未关联', note: '不绑定预置组' },
              ...(aliasOptions ?? []).map((option) => ({ value: option, label: option })),
              ...(alias !== '' && !(aliasOptions ?? []).includes(alias)
                ? [{ value: alias, label: alias, note: '当前绑定（不在列表中）' }]
                : []),
            ]}
          />
          <span className="muted">
            {aliasOptions === undefined
              ? '读取预置组…'
              : aliasOptions === null
                ? '预置组读取失败；保留当前绑定，保存不受影响。'
                : aliasOptions.length === 0
                  ? '还没有预置上游组。'
                  : '绑定只存别名，凭据在网关 Secret。'}
          </span>
        </div>
      </div>

      <ModelRowsEditor
        rows={rows}
        alias={alias.trim() === '' ? null : alias.trim()}
        onUpdate={updateRow}
        onAdd={addRow}
        onRemove={removeRow}
      />

      <details>
        <summary>data JSON</summary>
        <pre className="mono">{JSON.stringify(rowsToData(rows), null, 2)}</pre>
      </details>

      {formError !== null ? (
        <div className="banner banner-error" role="alert">
          {formError}
        </div>
      ) : null}
      <ErrorBanner error={error} />

      {dirty ? (
        <div className="save-bar">
          <span className="muted">未保存的更改</span>
          <div className="row">
            {!isNew ? (
              <button type="button" className="btn btn-ghost" onClick={discard} disabled={busy}>
                放弃
              </button>
            ) : null}
            <button type="button" className="btn btn-primary" onClick={() => void save()} disabled={busy}>
              {busy ? '保存中…' : isNew ? '创建' : '保存'}
            </button>
          </div>
        </div>
      ) : null}
    </>
  );
}

function ModelRowsEditor({
  rows,
  alias,
  onUpdate,
  onAdd,
  onRemove,
}: {
  rows: ModelEntryRow[];
  /** profile 关联的预置上游组：导入名单默认取它，null = 协议默认槽。 */
  alias: string | null;
  onUpdate: (index: number, patch: Partial<ModelEntryRow>) => void;
  onAdd: (seed?: Partial<Omit<ModelEntryRow, 'key'>>) => void;
  onRemove: (index: number) => void;
}) {
  const [protocol, setProtocol] = useState<GatewayProtocol>('responses');
  const [group, setGroup] = useState(alias ?? '');
  const [source, setSource] = useState<{ alias: string; protocol: GatewayProtocol } | null>(null);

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

  const modelIds = modelsQuery.data ?? [];
  const groupOptions = [
    { value: '', label: '协议默认槽' },
    ...(protocolUpstreams.data?.groups ?? []).map((entry) => ({ value: entry.alias, label: entry.alias })),
    ...(group !== '' && !(protocolUpstreams.data?.groups ?? []).some((entry) => entry.alias === group)
      ? [{ value: group, label: group, note: '不在该协议列表' }]
      : []),
  ];
  const sourceText =
    source === null
      ? null
      : `${source.alias === '' ? '协议默认槽' : `预置组 ${source.alias}`} · ${PROTOCOL_LABEL[source.protocol]}`;

  return (
    <section className="card config-models">
      <div className="section-head">
        <h3>模型映射</h3>
        <button type="button" className="btn btn-small" onClick={() => onAdd()}>
          <Icon name="plus" size={14} /> 添加模型
        </button>
      </div>

      <div className="table-scroll">
        <table className="table config-model-table">
          <thead>
            <tr>
              <th>菜单显示名</th>
              <th>实际请求模型</th>
              <th>上下文窗口</th>
              <th>思考等级</th>
              <th>默认</th>
              <th aria-label="操作" />
            </tr>
          </thead>
          <tbody>
            {rows.map((row, index) => (
              <tr key={row.key}>
                <td>
                  <input
                    aria-label="菜单显示名"
                    value={row.displayName}
                    onChange={(event) => onUpdate(index, { displayName: event.target.value })}
                    placeholder="例如 DeepSeek V4 Flash"
                  />
                </td>
                <td>
                  <input
                    aria-label="实际请求模型"
                    className="mono"
                    value={row.model}
                    onChange={(event) => onUpdate(index, { model: event.target.value })}
                    placeholder="例如 deepseek/deepseek-v4-flash"
                  />
                </td>
                <td>
                  <input
                    aria-label="上下文窗口"
                    value={row.contextWindow}
                    onChange={(event) => onUpdate(index, { contextWindow: event.target.value })}
                    placeholder="400k / 1M"
                  />
                </td>
                <td>
                  <div className="config-levels" role="group" aria-label="思考等级">
                    {sortReasoningLevels([
                      ...new Set([...REASONING_LEVEL_OPTIONS, ...row.reasoningLevels]),
                    ]).map((level) => {
                      const checked = row.reasoningLevels.includes(level);
                      return (
                        <button
                          key={level}
                          type="button"
                          className={`config-level${checked ? ' active' : ''}`}
                          aria-pressed={checked}
                          onClick={() =>
                            onUpdate(index, {
                              reasoningLevels: sortReasoningLevels(
                                checked
                                  ? row.reasoningLevels.filter((item) => item !== level)
                                  : [...row.reasoningLevels, level],
                              ),
                            })
                          }
                        >
                          {level}
                        </button>
                      );
                    })}
                  </div>
                </td>
                <td>
                  <SelectMenu
                    ariaLabel="默认思考等级"
                    className="select-inline"
                    value={row.defaultReasoning}
                    onChange={(value) => onUpdate(index, { defaultReasoning: value })}
                    options={[
                      { value: '', label: '未设置' },
                      ...row.reasoningLevels.map((level) => ({ value: level, label: level })),
                    ]}
                  />
                </td>
                <td>
                  <button
                    type="button"
                    className="btn btn-ghost btn-small config-danger"
                    onClick={() => onRemove(index)}
                    aria-label={`删除模型 ${row.model || '空白条目'}`}
                    title="删除模型"
                  >
                    <Icon name="trash" size={14} />
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {rows.length === 0 ? <p className="muted">暂无条目，请添加模型。</p> : null}

      <details>
        <summary>导入上游模型</summary>
        <div className="config-import-body">
          <div className="row">
            <SelectMenu
              ariaLabel="上游协议"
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
          <p className="muted">
            {sourceText ?? '选择协议与来源后拉取；只读，不影响激活或保存。'}
            {protocolUpstreams.data?.activeAlias != null
              ? ` · 该协议默认槽：${protocolUpstreams.data.activeAlias}`
              : ''}
          </p>
          <ErrorBanner error={protocolUpstreams.error} />
          <ErrorBanner error={modelsQuery.error} />
          {modelIds.length > 0 ? (
            <div className="config-chips">
              {modelIds.map((model) => {
                const added = rows.some((row) => row.model.trim() === model);
                return (
                  <button
                    key={model}
                    type="button"
                    className={`config-chip mono${added ? ' added' : ''}`}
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
            <p className="muted">名单为空。</p>
          ) : null}
        </div>
      </details>
    </section>
  );
}

// ---- 删除对话框（二段确认）----

function DeleteProfileDialog({
  profile,
  onDone,
  onCancel,
}: {
  profile: CatalogProfile;
  onDone: (message: string) => void;
  onCancel: () => void;
}) {
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const deleteInFlight = useRef(false);

  async function onDelete() {
    if (deleteInFlight.current) return;
    deleteInFlight.current = true;
    setBusy(true);
    setError(null);
    try {
      // 204 成功；被容器引用时 409（契约：引用时拒绝删除）——ErrorBanner 呈现后端 message
      await withNetworkGuard(() => deleteProfile(profile.id));
      onDone('profile 已删除');
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      deleteInFlight.current = false;
    }
  }

  return (
    <Dialog title={`删除 · ${profile.name}`} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <p>
          删除 profile <strong>{profile.name}</strong>（<span className="mono">{profile.id}</span>
          ）？被容器引用时服务端会拒绝。
        </p>
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-danger" onClick={() => void onDelete()} disabled={busy}>
            {busy ? '删除中…' : '确认删除'}
          </button>
          <button type="button" className="btn btn-ghost" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}
