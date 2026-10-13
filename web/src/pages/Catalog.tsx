import { useCallback, useEffect, useId, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import type { GatewayProtocol, Schemas } from '../api/client';
import { isRecord, withNetworkGuard } from '../api/client';
import {
  createProfile,
  deleteProfile,
  gatewayConfig,
  gatewayProtocolUpstreams,
  getProfile,
  listProfiles,
  gatewayUpstreams,
  listUpstreamModels,
  updateProfile,
} from '../api/endpoints';
import {
  Dialog,
  EmptyState,
  ErrorBanner,
  Icon,
  InfoBanner,
  Loading,
  SelectMenu,
  type SelectOption,
  useDismissPanel,
  useFloatingPanel,
} from '../ui';
import { ActivateDialog } from './CatalogActivateDialog';
import { entriesOf } from '../catalog';
import { navigate } from '../router';

type CatalogProfile = Schemas['CatalogProfile'];

// 编辑页保存成功后的跨页提示（一次性）：编辑页 navigate 前写入，列表页挂载时消费。
let pendingNotice: string | null = null;

/** 列表按 framework 分组（provider 扩展位）：组序与组内序都保持后端排序
 *  （服务端 `ORDER BY framework, name, id`）——不在客户端再排一次，避免两套排序规则。 */
function groupProfilesByFramework(profiles: CatalogProfile[]): Array<[string, CatalogProfile[]]> {
  const groups = new Map<string, CatalogProfile[]>();
  for (const profile of profiles) {
    const bucket = groups.get(profile.framework);
    if (bucket !== undefined) bucket.push(profile);
    else groups.set(profile.framework, [profile]);
  }
  return [...groups.entries()];
}

export default function Catalog() {
  const [profiles, setProfiles] = useState<CatalogProfile[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(() => {
    const carried = pendingNotice;
    pendingNotice = null;
    return carried;
  });
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [deleting, setDeleting] = useState<CatalogProfile | null>(null);
  const [activating, setActivating] = useState<CatalogProfile | null>(null);
  const inFlight = useRef(false);
  // 当前全局上游（列表头部对照用，#144：profile 的模型名单需与该上游匹配）
  // 与预置上游组（#146：alias 绑定的命中判定基准）。
  const [upstream, setUpstream] = useState<string | null>(null);
  const [upstreamFailed, setUpstreamFailed] = useState(false);
  const [activeAlias, setActiveAlias] = useState<string | null>(null);

  const refresh = useCallback(async () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setRefreshing(true);
    setError(null);
    try {
      const res = await withNetworkGuard(() => listProfiles());
      setProfiles(res.items);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
      setRefreshing(false);
      inFlight.current = false;
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  useEffect(() => {
    void (async () => {
      try {
        setUpstream((await withNetworkGuard(() => gatewayConfig())).upstreamBaseURL);
      } catch {
        setUpstreamFailed(true);
      }
      try {
        setActiveAlias((await withNetworkGuard(() => gatewayUpstreams())).activeAlias ?? null);
      } catch {
        setActiveAlias(null); // 读取失败：不做命中标记（不谎报「生效中」），绑定列照常展示
      }
    })();
  }, []);

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <p className="eyebrow">模型目录</p>
          <h2>模型目录</h2>
          <p className="muted">
            当前全局上游：
            {upstream !== null ? <span className="mono">{upstream}</span> : upstreamFailed ? '读取失败' : '读取中…'}
            {activeAlias !== null ? (
              <>
                {' · 生效预置组：'}
                <span className="alias-hit">{activeAlias}</span>
              </>
            ) : null}
          </p>
        </div>
        <div className="row">
          <button type="button" className="btn" onClick={() => void refresh()} disabled={refreshing}>
            <Icon name="refresh" />
            {refreshing ? '刷新中…' : '刷新'}
          </button>
          <button type="button" className="btn btn-primary" onClick={() => navigate('/catalog/new')}>
            <Icon name="plus" />
            新建 profile
          </button>
        </div>
      </div>
      <ErrorBanner error={error} />
      {notice !== null ? <InfoBanner title={notice} /> : null}
      {loading && profiles.length === 0 ? (
        <Loading />
      ) : profiles.length === 0 ? (
        <EmptyState>
          <strong>{error === null ? '暂无 profile' : '暂时无法读取 profile'}</strong>
          <span>{error === null ? '可以先新建一个模型目录。' : '请检查控制面连接后重试。'}</span>
          {error !== null ? <button type="button" className="btn btn-small" onClick={() => void refresh()} disabled={refreshing}><Icon name="refresh" size={14} /> 重试</button> : null}
        </EmptyState>
      ) : (
        <div className="catalog-groups">
          {groupProfilesByFramework(profiles).map(([framework, items]) => (
            <section key={framework} className="catalog-group">
              <div className="catalog-group-head">
                <span className="framework-chip">{framework}</span>
                <span className="muted">{items.length} 个 profile</span>
              </div>
              <div className="table-scroll">
                <table className="table">
                  <thead>
                    <tr>
                      <th>ID</th>
                      <th>名称</th>
                      <th>关联上游</th>
                      <th>更新时间</th>
                      <th>模型条目</th>
                      <th />
                    </tr>
                  </thead>
                  <tbody>
                    {items.map((p) => (
                      <tr key={p.id}>
                        <td className="mono">{p.id}</td>
                        <td>{p.name}</td>
                        <td>
                          {p.upstreamAlias == null ? (
                            <span className="muted">—</span>
                          ) : (
                            <>
                              <span className="mono">{p.upstreamAlias}</span>
                              {p.upstreamAlias === activeAlias ? <span className="alias-hit" title="该组就是当前生效的预置上游组">生效中</span> : null}
                            </>
                          )}
                        </td>
                        <td>{p.updatedAt}</td>
                        <td>{entryCount(p)}</td>
                        <td className="row">
                          <button type="button" className="btn btn-small" onClick={() => navigate(`/catalog/${encodeURIComponent(p.id)}`)}>
                            <Icon name="edit" size={14} />
                            查看 / 编辑
                          </button>
                          <button type="button" className="btn btn-small" onClick={() => setActivating(p)}>
                            <Icon name="download" size={14} />
                            激活到容器
                          </button>
                          <button type="button" className="btn btn-small btn-danger btn-icon-only" onClick={() => setDeleting(p)} title={`删除 profile ${p.id}`} aria-label={`删除 profile ${p.id}`}>
                            <Icon name="trash" size={14} />
                          </button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>
          ))}
        </div>
      )}

      {deleting !== null ? (
        <DeleteProfileDialog
          profile={deleting}
          onDone={(message) => {
            setDeleting(null);
            setNotice(message);
            void refresh();
          }}
          onCancel={() => setDeleting(null)}
        />
      ) : null}
      {activating !== null ? (
        <ActivateDialog
          profile={activating}
          upstream={upstream}
          upstreamFailed={upstreamFailed}
          activeAlias={activeAlias}
          onCancel={() => setActivating(null)}
        />
      ) : null}

      <UpstreamModels />
    </div>
  );
}

export function CatalogProfileEditor({ id }: { id: string }) {
  const isNew = id === 'new';
  const [profile, setProfile] = useState<CatalogProfile | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(!isNew);
  // 关联上游下拉的候选项（预置组别名）；读取失败 = null（表单显式提示，不阻断保存）。
  const [aliasOptions, setAliasOptions] = useState<string[] | null>(null);

  useEffect(() => {
    void (async () => {
      try {
        setAliasOptions((await withNetworkGuard(() => gatewayUpstreams())).groups.map((g) => g.alias));
      } catch {
        setAliasOptions(null);
      }
    })();
  }, []);

  useEffect(() => {
    if (isNew) return;
    void (async () => {
      try {
        setProfile(await withNetworkGuard(() => getProfile(id)));
      } catch (err) {
        setError(err);
      } finally {
        setLoading(false);
      }
    })();
  }, [id, isNew]);

  const editing = isNew ? { mode: 'create' as const } : profile === null ? null : { mode: 'edit' as const, profile };

  return (
    <div className="page profile-editor-page">
      <div className="profile-editor-head">
        <button type="button" className="back-link back-button" onClick={() => navigate('/catalog')}>
          <Icon name="arrow-left" size={15} /> 返回模型目录
        </button>
        {isNew ? <h2>新建 profile</h2> : null}
      </div>
      {loading ? <Loading label="正在读取 profile…" /> : null}
      {error !== null ? <ErrorBanner error={error} /> : null}
      {editing !== null ? (
        <ProfileForm
          editing={editing}
          aliasOptions={aliasOptions}
          layout="page"
          onDone={(message) => {
            if (message !== undefined) pendingNotice = message;
            navigate('/catalog');
          }}
          onCancel={() => navigate('/catalog')}
        />
      ) : !loading && error === null ? (
        <EmptyState>
          <strong>找不到这个 profile</strong>
          <button type="button" className="btn" onClick={() => navigate('/catalog')}>返回模型目录</button>
        </EmptyState>
      ) : null}
    </div>
  );
}

/** codex 框架 data 为 entries 容器；其它框架为任意对象（形状规则见 ../catalog.ts）。 */
function entryCount(p: CatalogProfile): number | string {
  const entries = entriesOf(p.data);
  return entries === null ? '—' : entries.length;
}

// ---- 创建 / 编辑对话框 ----

const DEFAULT_CONTEXT_WINDOW = 400000;
const DEFAULT_REASONING_LEVELS = ['low', 'medium', 'high', 'xhigh'];
const REASONING_LEVEL_OPTIONS = ['low', 'medium', 'high', 'xhigh', 'max', 'ultra'];
/** 思考等级规范顺序（低→高）：展示、勾选与持久化都用它，不受点击先后影响。
 *  含历史档位 none/minimal（旧数据可取消不可新增）；未知值保持相对次序排在末尾。 */
const REASONING_LEVEL_ORDER = ['none', 'minimal', ...REASONING_LEVEL_OPTIONS];

function sortReasoningLevels(levels: string[]): string[] {
  const rankOf = (level: string) => {
    const index = REASONING_LEVEL_ORDER.indexOf(level);
    return index === -1 ? REASONING_LEVEL_ORDER.length : index;
  };
  return [...levels].sort((a, b) => rankOf(a) - rankOf(b));
}

type ModelEntryRow = {
  key: string;
  displayName: string;
  model: string;
  contextWindow: string;
  reasoningLevels: string[];
  defaultReasoning: string;
};

type CatalogModel = Schemas['UpstreamModel'];

let nextModelRowKey = 0;

function newModelEntryRow(seed: Partial<Omit<ModelEntryRow, 'key'>> = {}): ModelEntryRow {
  nextModelRowKey += 1;
  const rawContextWindow = seed.contextWindow ?? String(DEFAULT_CONTEXT_WINDOW);
  return {
    key: `model-row-${nextModelRowKey}`,
    displayName: seed.displayName ?? '',
    model: seed.model ?? '',
    contextWindow: formatContextWindow(rawContextWindow),
    reasoningLevels: sortReasoningLevels(seed.reasoningLevels ?? [...DEFAULT_REASONING_LEVELS]),
    defaultReasoning: seed.defaultReasoning ?? 'high',
  };
}

function parseObjectJSON(text: string): Record<string, unknown> | null {
  try {
    const parsed: unknown = JSON.parse(text);
    return isRecord(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

/** 上下文窗口解析：支持纯数字与 k/M 单位（400k / 1M / 1.5M），非法返回 null。 */
function parseContextWindow(text: string): number | null {
  const trimmed = text.trim().toLowerCase();
  const match = /^(\d+(?:\.\d+)?)([km]?)$/.exec(trimmed);
  if (match === null) return null;
  const base = Number(match[1]);
  const unit = match[2];
  const value = unit === 'k' ? base * 1000 : unit === 'm' ? base * 1_000_000 : base;
  if (!Number.isFinite(value) || !Number.isInteger(value) || value < 1) return null;
  return value;
}

/** 上下文窗口展示：能整除就用紧凑单位（400000 → 400k、1000000 → 1M），否则原样。 */
function formatContextWindow(text: string): string {
  const value = parseContextWindow(text);
  if (value === null) return text;
  if (value % 1_000_000 === 0) return `${value / 1_000_000}M`;
  if (value % 1000 === 0) return `${value / 1000}k`;
  return String(value);
}

function modelRowsFromData(data: unknown): ModelEntryRow[] | null {
  const entries = entriesOf(data);
  if (entries === null) return null;
  return entries.map((entry) => {
    if (!isRecord(entry)) return newModelEntryRow();
    const reasoningLevels = Array.isArray(entry.reasoningLevels)
      ? entry.reasoningLevels.filter((value): value is string => typeof value === 'string' && value !== '')
      : [...DEFAULT_REASONING_LEVELS];
    const defaultReasoning =
      typeof entry.defaultReasoning === 'string' && reasoningLevels.includes(entry.defaultReasoning)
        ? entry.defaultReasoning
        : reasoningLevels.includes('high')
          ? 'high'
          : reasoningLevels[0] ?? '';
    return newModelEntryRow({
      displayName: typeof entry.displayName === 'string' ? entry.displayName : '',
      model: typeof entry.model === 'string' ? entry.model : '',
      contextWindow: typeof entry.contextWindow === 'number' ? formatContextWindow(String(entry.contextWindow)) : '',
      reasoningLevels,
      defaultReasoning,
    });
  });
}

function modelEntryToJSON(row: ModelEntryRow): Record<string, unknown> {
  // 校验（validateModelRows）先行，此处 parse 必成功；进 JSON 前换算回纯数字。
  const entry: Record<string, unknown> = {
    displayName: row.displayName.trim(),
    model: row.model.trim(),
    contextWindow: parseContextWindow(row.contextWindow) ?? 0,
    reasoningLevels: row.reasoningLevels,
  };
  if (row.defaultReasoning !== '') entry.defaultReasoning = row.defaultReasoning;
  return entry;
}

function validateModelRows(rows: ModelEntryRow[]): { data: Record<string, unknown> | null; error: string | null } {
  if (rows.length === 0) return { data: null, error: '至少保留一个模型条目。' };
  for (const [index, row] of rows.entries()) {
    const number = index + 1;
    if (row.displayName.trim() === '') return { data: null, error: `第 ${number} 行的菜单显示名不能为空。` };
    if (row.model.trim() === '') return { data: null, error: `第 ${number} 行的实际请求模型不能为空。` };
    if (parseContextWindow(row.contextWindow) === null) {
      return { data: null, error: `第 ${number} 行的上下文窗口需为大于 0 的整数或带单位（如 400k / 1M）。` };
    }
    if (row.reasoningLevels.length === 0) return { data: null, error: `第 ${number} 行至少选择一个思考等级。` };
    if (row.defaultReasoning !== '' && !row.reasoningLevels.includes(row.defaultReasoning)) {
      return { data: null, error: `第 ${number} 行的默认思考等级必须包含在思考等级列表中。` };
    }
  }
  return { data: { entries: rows.map(modelEntryToJSON) }, error: null };
}

function ProfileForm({
  editing,
  aliasOptions,
  onDone,
  onCancel,
  layout = 'dialog',
}: {
  editing: { mode: 'create' } | { mode: 'edit'; profile: CatalogProfile };
  /** 预置上游组别名候选（#146）；null = 列表读取失败。 */
  aliasOptions: string[] | null;
  onDone: (message: string) => void;
  onCancel: () => void;
  layout?: 'dialog' | 'page';
}) {
  const isEdit = editing.mode === 'edit';
  const initialDataText = isEdit ? JSON.stringify(editing.profile.data, null, 2) : JSON.stringify({ entries: [] }, null, 2);
  const initialData = parseObjectJSON(initialDataText);
  const [id, setId] = useState(isEdit ? editing.profile.id : '');
  const [framework, setFramework] = useState(isEdit ? editing.profile.framework : 'codex');
  const [name, setName] = useState(isEdit ? editing.profile.name : '');
  const [upstreamAlias, setUpstreamAlias] = useState(isEdit ? editing.profile.upstreamAlias ?? '' : '');
  const [dataText, setDataText] = useState(initialDataText);
  const [modelRows, setModelRows] = useState<ModelEntryRow[]>(() => modelRowsFromData(initialData) ?? [newModelEntryRow()]);
  const [error, setError] = useState<unknown>(null);
  const [parseError, setParseError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const saveInFlight = useRef(false);

  useEffect(() => {
    if (framework.trim() !== 'codex') return;
    setDataText(JSON.stringify({ entries: modelRows.map(modelEntryToJSON) }, null, 2));
  }, [framework, modelRows]);

  function updateModelRow(index: number, patch: Partial<ModelEntryRow>) {
    setModelRows((rows) =>
      rows.map((row, rowIndex) => {
        if (rowIndex !== index) return row;
        const next = { ...row, ...patch };
        if (patch.model !== undefined && (row.displayName.trim() === '' || row.displayName === row.model)) {
          next.displayName = patch.model;
        }
        if (patch.reasoningLevels !== undefined && next.defaultReasoning !== '' && !patch.reasoningLevels.includes(next.defaultReasoning)) {
          next.defaultReasoning = patch.reasoningLevels.includes('high') ? 'high' : patch.reasoningLevels[0] ?? '';
        }
        return next;
      }),
    );
  }

  function removeModel(index: number) {
    setModelRows((rows) => rows.filter((_, rowIndex) => rowIndex !== index));
  }

  async function onSave() {
    if (saveInFlight.current) return;
    setParseError(null);
    setError(null);
    const cleanId = id.trim();
    const cleanFramework = framework.trim();
    const cleanName = name.trim();
    if (cleanId === '' || cleanFramework === '' || cleanName === '') {
      setParseError('ID、框架和名称都不能为空。');
      return;
    }

    let data: Record<string, unknown>;
    if (cleanFramework === 'codex') {
      const result = validateModelRows(modelRows);
      if (result.error !== null || result.data === null) {
        setParseError(result.error ?? '模型条目无效。');
        return;
      }
      data = result.data;
    } else {
      const parsed = parseObjectJSON(dataText);
      if (parsed === null) {
        setParseError('data 必须是 JSON 对象（如 {"entries": [...]}）。');
        return;
      }
      data = parsed;
    }

    // 契约：upstreamAlias 缺省/null = 未关联（引用而非拥有，ADR 0010）。
    const cleanAlias = upstreamAlias.trim();
    const aliasPayload = cleanAlias === '' ? null : cleanAlias;

    saveInFlight.current = true;
    setBusy(true);
    try {
      if (isEdit) {
        await withNetworkGuard(() =>
          updateProfile(editing.profile.id, { framework: cleanFramework, name: cleanName, data, upstreamAlias: aliasPayload }),
        );
      } else {
        await withNetworkGuard(() => createProfile({ id: cleanId, framework: cleanFramework, name: cleanName, data, upstreamAlias: aliasPayload }));
      }
      onDone(isEdit ? 'profile 已更新' : 'profile 已创建');
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      saveInFlight.current = false;
    }
  }

  const formBody = (
      <div className="stack">
        <label className="field-label">
          ID
          <input
            className="mono"
            value={id}
            onChange={(e) => setId(e.target.value)}
            disabled={isEdit}
            placeholder="如 codex-default"
          />
        </label>
        <div className="field-label">
          框架
          <SelectMenu
            ariaLabel="框架"
            className="form-select"
            value={framework}
            onChange={setFramework}
            options={[
              { value: 'codex', label: 'codex' },
              { value: 'pi', label: 'pi' },
              { value: 'opencode', label: 'opencode' },
            ]}
          />
        </div>
        <label className="field-label">
          名称
          <input value={name} onChange={(e) => setName(e.target.value)} placeholder="展示名" />
        </label>
        <div className="field-label">
          <span>关联上游（可选）</span>
          <SelectMenu
            ariaLabel="关联上游"
            value={upstreamAlias}
            onChange={setUpstreamAlias}
            placeholder="— 未关联 —"
            disabled={aliasOptions !== null && aliasOptions.length === 0}
            options={[
              { value: '', label: '未关联', note: '不绑定任何预置组（名单取当前全局上游）' },
              ...(aliasOptions ?? []).map((alias) => ({ value: alias, label: alias })),
              // 已绑定但列表里没有（预置组被删/列表读取失败）：保留现值，避免静默解绑
              ...(upstreamAlias !== '' && !(aliasOptions ?? []).includes(upstreamAlias)
                ? [{ value: upstreamAlias, label: upstreamAlias, note: '当前绑定（不在预置组列表中）' }]
                : []),
            ]}
          />
          <span className="muted">
            {aliasOptions === null
              ? '预置组列表读取失败——保留当前绑定，保存不受影响。'
              : aliasOptions.length === 0
                ? '网关 Secret 里还没有预置上游组（upstream-&lt;alias&gt;-base-url / -api-key，见 ADR 0010）。'
                : '绑定只存别名；baseURL / key 始终只在网关 Secret（引用而非拥有）。'}
          </span>
        </div>

        {framework.trim() === 'codex' ? (
          <ModelMappingEditor
            upstreamAlias={upstreamAlias.trim() === '' ? null : upstreamAlias.trim()}
            rows={modelRows}
            onUpdate={updateModelRow}
            onAdd={(seed) => setModelRows((rows) => [...rows, newModelEntryRow(seed)])}
            onRemove={removeModel}
          />
        ) : (
          <label className="field-label">
            data（raw JSON）
            <span className="muted">当前后端只为 codex 定义模型条目字段，其他框架保留原始 JSON。</span>
            <textarea
              className="mono textarea"
              value={dataText}
              onChange={(e) => setDataText(e.target.value)}
              rows={12}
              spellCheck={false}
            />
          </label>
        )}

        {parseError !== null ? (
          <div className="banner banner-error" role="alert">
            {parseError}
          </div>
        ) : null}
        <ErrorBanner error={error} />
        <div className={`row form-actions${layout === 'page' ? ' form-actions-sticky' : ''}`}>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void onSave()}
            disabled={busy || id.trim() === '' || framework.trim() === '' || name.trim() === ''}
          >
            <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '保存中…' : '保存'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            <Icon name="x" size={14} /> 取消
          </button>
        </div>
      </div>
  );

  if (layout === 'page') return <section className="card profile-form-card">{formBody}</section>;
  return (
    <Dialog title={isEdit ? `编辑 profile · ${editing.profile.id}` : '新建 profile'} onDismiss={onCancel} dismissDisabled={busy}>
      {formBody}
    </Dialog>
  );
}

function ModelMappingEditor({
  rows,
  upstreamAlias,
  onUpdate,
  onAdd,
  onRemove,
}: {
  rows: ModelEntryRow[];
  /** profile 关联的预置上游组（#146）：名单按它取；null = 当前全局上游。 */
  upstreamAlias: string | null;
  onUpdate: (index: number, patch: Partial<ModelEntryRow>) => void;
  onAdd: (seed?: Partial<Omit<ModelEntryRow, 'key'>>) => void;
  onRemove: (index: number) => void;
}) {
  const [upstreamModels, setUpstreamModels] = useState<CatalogModel[] | null>(null);
  const [selectedModel, setSelectedModel] = useState('');
  const [loadingModels, setLoadingModels] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const modelListId = useId();

  async function loadModels() {
    if (loadingModels) return;
    setLoadingModels(true);
    setError(null);
    try {
      const result = await withNetworkGuard(() => listUpstreamModels(upstreamAlias ?? undefined));
      setUpstreamModels(result.models);
      setSelectedModel('');
    } catch (err) {
      setError(err);
    } finally {
      setLoadingModels(false);
    }
  }

  function addSelectedModel() {
    const model = selectedModel.trim();
    if (model === '') return;
    if (rows.some((row) => row.model.trim() === model)) {
      setError(new Error(`模型「${model}」已经添加。`));
      return;
    }
    onAdd({ displayName: model, model });
    setSelectedModel('');
  }

  return (
    <section className="model-mapping" aria-labelledby="model-mapping-title">
      <div className="model-mapping-head">
        <div>
          <h3 id="model-mapping-title">模型映射</h3>
          <p className="muted">编辑模型映射，保存时自动生成 <span className="mono">data.entries</span>。</p>
        </div>
        <div className="row">
          <button type="button" className="btn btn-small" onClick={() => void loadModels()} disabled={loadingModels}>
            <Icon name="refresh" size={14} className={loadingModels ? 'spin' : undefined} /> {loadingModels ? '获取中…' : '获取上游模型'}
          </button>
          <button type="button" className="btn btn-small btn-primary" onClick={() => onAdd()}>
            <Icon name="plus" size={14} /> 添加模型
          </button>
          {/* 取数来源明示（#144）：端点无参数，恒取当前生效上游——与该 profile 的预期上游不一定一致 */}
          <span
            className="muted model-source-note"
            title={
              upstreamAlias === null
                ? 'profile 未关联预置组：名单取当前生效的全局上游'
                : `profile 关联预置组「${upstreamAlias}」：名单按该组凭据取（凭据只在 Secret）`
            }
          >
            {upstreamAlias === null ? '名单取自当前全局上游' : `名单取自关联上游：${upstreamAlias}`}
          </span>
        </div>
      </div>
      {upstreamModels !== null ? (
        <div className="model-quick-add">
          <label className="field-label" htmlFor={modelListId}>快速添加上游模型</label>
          <input
            id={modelListId}
            value={selectedModel}
            onChange={(event) => setSelectedModel(event.target.value)}
            placeholder="搜索或输入模型 ID"
          />
          <button
            type="button"
            className="btn btn-small btn-primary"
            onClick={addSelectedModel}
            disabled={selectedModel.trim() === ''}
          >
            <Icon name="plus" size={14} /> 添加所选模型
          </button>
          {upstreamModels.length > 0 ? (
            <div className="model-quick-list" aria-label="上游模型快速添加">
              {[...new Set(upstreamModels.map((model) => model.id))].map((model) => {
                const added = rows.some((row) => row.model.trim() === model);
                return (
                  <button
                    key={model}
                    type="button"
                    className={`model-chip${added ? ' added' : ''}`}
                    onClick={() => {
                      if (!added) onAdd({ displayName: model, model });
                    }}
                    disabled={added}
                    title={added ? '已添加' : `添加 ${model}`}
                  >
                    <span className="mono">{model}</span>
                    <Icon name={added ? 'check' : 'plus'} size={13} />
                  </button>
                );
              })}
            </div>
          ) : null}
        </div>
      ) : null}
      <ErrorBanner error={error} />
      <div className="model-mapping-scroll">
        <table className="model-mapping-table">
          <thead>
            <tr>
              <th>菜单显示名</th>
              <th>实际请求模型</th>
              <th>上下文窗口</th>
              <th>思考等级（可多选）</th>
              <th>默认思考</th>
              <th aria-label="操作" />
            </tr>
          </thead>
          <tbody>
            {rows.map((row, index) => (
              <ModelMappingRow key={row.key} row={row} onUpdate={(patch) => onUpdate(index, patch)} onRemove={() => onRemove(index)} />
            ))}
          </tbody>
        </table>
      </div>
      {rows.length === 0 ? <p className="muted">暂无条目，请添加模型。</p> : null}
      {/* 自动生成的 JSON 直接展示（无折叠、无独立滚动条——整页只有一个滚动条） */}
      <section className="model-json-preview" aria-label="自动生成的 JSON">
        <div className="model-json-head">
          <Icon name="check" size={14} />
          <span>自动生成 <span className="mono">data.entries</span> JSON</span>
        </div>
        <pre className="json-preview mono">{JSON.stringify({ entries: rows.map(modelEntryToJSON) }, null, 2)}</pre>
      </section>
    </section>
  );
}

function ModelMappingRow({
  row,
  onUpdate,
  onRemove,
}: {
  row: ModelEntryRow;
  onUpdate: (patch: Partial<ModelEntryRow>) => void;
  onRemove: () => void;
}) {
  return (
    <tr>
      <td>
        <input aria-label="菜单显示名" value={row.displayName} onChange={(e) => onUpdate({ displayName: e.target.value })} placeholder="例如 DeepSeek V4 Flash" />
      </td>
      <td>
        <input aria-label="实际请求模型" value={row.model} onChange={(e) => onUpdate({ model: e.target.value })} placeholder="例如 deepseek/deepseek-v4-flash" />
      </td>
      <td>
        <input
          aria-label="上下文窗口"
          inputMode="text"
          value={row.contextWindow}
          onChange={(e) => onUpdate({ contextWindow: e.target.value })}
          onBlur={(e) => onUpdate({ contextWindow: formatContextWindow(e.target.value) })}
          placeholder="400k / 1M"
        />
      </td>
      <td>
        <ReasoningLevelsPicker value={row.reasoningLevels} onChange={(reasoningLevels) => onUpdate({ reasoningLevels })} />
      </td>
      <td>
        <SelectMenu
          ariaLabel="默认思考等级"
          className="select-inline"
          value={row.defaultReasoning}
          onChange={(value) => onUpdate({ defaultReasoning: value })}
          placeholder="未设置"
          disabled={row.reasoningLevels.length === 0}
          options={row.reasoningLevels.map((level) => ({ value: level, label: level }))}
        />
      </td>
      <td>
        <button type="button" className="btn btn-small btn-danger btn-icon-only" onClick={onRemove} aria-label={`删除模型 ${row.model || '空白条目'}`} title="删除模型"><Icon name="trash" size={14} /></button>
      </td>
    </tr>
  );
}

/** 思考等级多选：与 SelectMenu 同一套浮层机制（portal + fixed + 一律向下），
 *  不再用 details 内联撑开——那会把表格行拉高、菜单与行内容错位。 */
function ReasoningLevelsPicker({ value, onChange }: { value: string[]; onChange: (value: string[]) => void }) {
  const [open, setOpen] = useState(false);
  const rootRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const { panelRef, panelPos } = useFloatingPanel(open, triggerRef);
  useDismissPanel(
    open,
    () => {
      setOpen(false);
      triggerRef.current?.focus();
    },
    [rootRef, panelRef],
  );

  return (
    <div ref={rootRef} className={`reasoning-select${open ? ' open' : ''}`}>
      <button
        ref={triggerRef}
        type="button"
        className={`select-trigger${value.length > 0 ? '' : ' placeholder'}`}
        aria-label="思考等级（可多选）"
        aria-haspopup="listbox"
        aria-expanded={open}
        title={value.join(', ')}
        onClick={() => setOpen((current) => !current)}
      >
        <span className="select-trigger-value">{value.length > 0 ? value.join(', ') : '未设置'}</span>
        <Icon name="chevron-down" size={16} className="select-caret" />
      </button>
      {open && panelPos !== null
        ? createPortal(
            <div
              ref={panelRef}
              className="select-panel select-panel-portal"
              style={{
                left: panelPos.left,
                top: panelPos.top,
                minWidth: panelPos.minWidth,
                maxHeight: panelPos.maxHeight,
              }}
            >
              <div className="select-options">
                {(() => {
                  // 预设档位 ∪ 当前值：已存的旧档位（如 none/minimal）即使不在预设里
                  // 也保留在列表中，保证能取消勾选；新勾选只能从预设里来。
                  // 列表顺序恒为低→高（与勾选先后无关）。
                  const levels = sortReasoningLevels([...new Set([...REASONING_LEVEL_OPTIONS, ...value])]);
                  return levels.map((level) => {
                    const checked = value.includes(level);
                    return (
                      <label key={level} className="select-option reasoning-option">
                        <input
                          type="checkbox"
                          checked={checked}
                          onChange={() =>
                            onChange(
                              sortReasoningLevels(
                                checked ? value.filter((item) => item !== level) : [...value, level],
                              ),
                            )
                          }
                        />
                        <span>{level}</span>
                      </label>
                    );
                  });
                })()}
              </div>
            </div>,
            document.body,
          )
        : null}
    </div>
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
    <Dialog title={`删除 profile · ${profile.id}`} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <div>确认删除 profile「{profile.name}」（{profile.id}）？</div>
        <p className="muted">被容器引用时后端将拒绝删除（409）。</p>
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-danger" onClick={() => void onDelete()} disabled={busy}>
            {busy ? '删除中…' : '确认删除'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            <Icon name="x" size={14} /> 取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}

// ---- 上游模型查询（只读）：按预置组与协议分别查询；各来源结果与失败独立，不做跨组并集 ----

const PROTOCOLS: GatewayProtocol[] = ['responses', 'chat', 'messages'];
const PROTOCOL_LABEL: Record<GatewayProtocol, string> = {
  responses: 'Responses',
  chat: 'Chat Completions',
  messages: 'Messages',
};
// 默认槽的用途：该协议调用方实际走的端点；切换默认组影响此后的请求。
const PROTOCOL_PURPOSE: Record<GatewayProtocol, string> = {
  responses: '/v1/responses（常驻 /v1/models 缺省）',
  chat: '/v1/chat/completions',
  messages: '/v1/messages（Anthropic 目录分页）',
};

type ModelQueryResult = {
  key: string;
  source: string;
  outcome: { ok: true; models: string[] } | { ok: false; error: unknown };
};

function UpstreamModels() {
  const [protocol, setProtocol] = useState<GatewayProtocol>('responses');
  const [group, setGroup] = useState(''); // '' = 所选协议的默认槽
  const [view, setView] = useState<Schemas['GatewayUpstreamsView'] | null>(null);
  const [viewError, setViewError] = useState<unknown>(null);
  const [results, setResults] = useState<ModelQueryResult[]>([]);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  // 当前协议的预置组列表与默认槽当前组（只读）。
  useEffect(() => {
    let cancelled = false;
    setView(null);
    setViewError(null);
    const load = async () => {
      try {
        const res = await withNetworkGuard(() => gatewayProtocolUpstreams(protocol));
        if (!cancelled) setView(res);
      } catch (err) {
        if (!cancelled) setViewError(err);
      }
    };
    void load();
    return () => {
      cancelled = true;
    };
  }, [protocol]);

  const query = async () => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    const key = `${group}|${protocol}`;
    const source = group === ''
      ? `默认槽 · ${PROTOCOL_LABEL[protocol]}`
      : `预置组「${group}」 · ${PROTOCOL_LABEL[protocol]}`;
    let outcome: ModelQueryResult['outcome'];
    try {
      const res = await withNetworkGuard(() => listUpstreamModels(group === '' ? undefined : group, protocol));
      outcome = { ok: true, models: res.models.map((m) => m.id) };
    } catch (err) {
      outcome = { ok: false, error: err };
    }
    setResults((prev) => [...prev.filter((r) => r.key !== key), { key, source, outcome }]);
    busyRef.current = false;
    setBusy(false);
  };

  const protocolOptions = PROTOCOLS.map((p) => ({ value: p, label: PROTOCOL_LABEL[p] }));
  const groupOptions: SelectOption[] = [
    { value: '', label: `默认槽（${PROTOCOL_LABEL[protocol]}）` },
    ...(view?.groups ?? []).map((g) => ({ value: g.alias, label: g.alias })),
  ];
  const activeText = view === null ? (viewError === null ? '读取中…' : '读取失败') : view.activeAlias ?? '无匹配预置组';

  return (
    <section className="card">
      <div className="section-title"><Icon name="network" size={17} /><h3>上游模型查询（只读）</h3></div>
      <div className="row">
        <SelectMenu
          ariaLabel="查询协议"
          value={protocol}
          options={protocolOptions}
          onChange={(value) => {
            const next = PROTOCOLS.find((p) => p === value);
            if (next !== undefined) setProtocol(next);
          }}
        />
        <SelectMenu ariaLabel="查询预置组" value={group} options={groupOptions} onChange={setGroup} />
        <button type="button" className="btn btn-soft" onClick={() => void query()} disabled={busy}>
          <Icon name="download" size={14} /> {busy ? '查询中…' : '拉取名单'}
        </button>
      </div>
      <p className="muted">
        {PROTOCOL_LABEL[protocol]} 默认用途：{PROTOCOL_PURPOSE[protocol]}；配置读取时的默认组：{activeText}。查询只读，不激活组，不影响保存或推理。
      </p>
      <ErrorBanner error={viewError} />
      {busy ? <Loading label="正在读取上游模型名单…" /> : null}
      <div className="stack">
        {results.map((r) => (
          <div key={r.key} className="stack">
            <div className="muted">来源：{r.source}</div>
            {r.outcome.ok ? (
              r.outcome.models.length === 0 ? (
                <p className="muted">（空名单）</p>
              ) : (
                <ul className="list">
                  {r.outcome.models.map((id, index) => (
                    <li key={index} className="mono">
                      {id}
                    </li>
                  ))}
                </ul>
              )
            ) : (
              <ErrorBanner error={r.outcome.error} />
            )}
          </div>
        ))}
      </div>
      {results.length > 0 ? (
        <div className="row">
          <button type="button" className="btn" onClick={() => setResults([])} disabled={busy}>
            清空结果
          </button>
        </div>
      ) : null}
    </section>
  );
}
