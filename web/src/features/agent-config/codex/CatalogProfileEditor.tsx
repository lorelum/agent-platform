import { useEffect, useLayoutEffect, useRef, useState, type CSSProperties } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate } from 'react-router-dom';
import type { GatewayProtocol, Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { FormField } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Loading, PageHeader, PageShell, SectionCard } from '@/components/Layout';
import { SelectMenu } from '@/components/SelectMenu';
import { Tooltip } from '@/components/Tooltip';
import { AGENT_CONFIG_PATHS } from '@/features/agent-config/AgentConfigTabs';
import {
  providedBindings as gatewayUpstreams,
  providedModels as listUpstreamModels,
} from '@/features/agent-config/provided-models';
import { PROTOCOLS, PROTOCOL_LABEL } from '@/lib/protocols';
import { slugifyId } from '@/lib/slug';
import { createProfile, getProfile, updateProfile } from './api';
import { ActivateDialog } from './CatalogActivateDialog';
import {
  DEFAULT_CONTEXT_WINDOW,
  DEFAULT_REASONING_LEVELS,
  formatContextWindow,
  modelRowsFromData,
  newModelEntryRow,
  sortReasoningLevels,
  validateModelRows,
  type ModelEntryRow,
} from './catalog-model';

type CatalogProfile = Schemas['CatalogProfile'];

const KEY = {
  profiles: queryKeys.agentConfig.catalogProfiles('codex'),
  profile: (id: string) => ['catalog', 'profile', id] as const,
  upstreams: queryKeys.agentConfig.providedBindings('responses'),
  protocolUpstreams: (protocol: GatewayProtocol) => queryKeys.agentConfig.providedBindings(protocol),
  upstreamModels: (alias: string, protocol: GatewayProtocol) =>
    ['provided', 'models', alias, protocol, 'catalog-options'] as const,
};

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
          activeAlias={upstreamsQuery.data?.activeAlias ?? null}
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
  activeAlias,
  onSaved,
  onApply,
}: {
  isNew: boolean;
  profile: CatalogProfile | null;
  /** 预置上游组别名；undefined = 读取中，null = 读取失败。 */
  aliasOptions: string[] | null | undefined;
  activeAlias: string | null;
  onSaved: (saved: CatalogProfile, message: string) => Promise<void>;
  onApply: () => void;
}) {
  const [id, setId] = useState(profile?.id ?? '');
  const [name, setName] = useState(profile?.name ?? '');
  const [alias, setAlias] = useState(profile?.upstreamAlias ?? '');
  const aliasManuallyChanged = useRef(false);
  useEffect(() => {
    if (
      isNew &&
      !aliasManuallyChanged.current &&
      activeAlias &&
      alias === '' &&
      (aliasOptions ?? []).includes(activeAlias)
    ) {
      setAlias(activeAlias);
    }
  }, [isNew, activeAlias, alias, aliasOptions]);
  const [rows, setRows] = useState<ModelEntryRow[]>(
    () => modelRowsFromData(profile?.data ?? null) ?? [newModelEntryRow()],
  );
  const [dirty, setDirty] = useState(isNew);
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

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
    const cleanId = id.trim() || (isNew ? slugifyId(cleanName, 'codex') : '');
    if (cleanName === '') {
      setFormError('名称必填。');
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
          <div className="catalog-meta-grid">
            <label className="form-field">
              <span className="form-label-row">名称</span>
              <input
                className="input"
                placeholder="如 OpenAI 主力目录"
                value={name}
                onChange={(event) => {
                  setName(event.target.value);
                  setDirty(true);
                }}
                autoFocus
              />
            </label>
            <label className="form-field">
              <span className="form-label-row">
                <span>ID</span>
                <span className="muted small" style={{ fontWeight: 400 }}>
                  {isNew ? '留空自动生成' : '不可修改'}
                </span>
              </span>
              <input
                className="input mono"
                value={id}
                placeholder={isNew ? '留空按名称自动生成' : undefined}
                onChange={(event) => {
                  setId(event.target.value);
                  setDirty(true);
                }}
                disabled={!isNew}
                autoComplete="off"
              />
            </label>
            <FormField
              label={
                <span className="row" style={{ gap: 5 }}>
                  <span>关联上游</span>
                  <Tooltip content="绑定只存别名，凭据保存在模型网关 Secret 中。">
                    <button
                      type="button"
                      className="catalog-field-tip"
                      aria-label="绑定只存别名，凭据保存在模型网关 Secret 中。"
                    >
                      <Icon name="info" size={13} />
                    </button>
                  </Tooltip>
                </span>
              }
              hint={
                aliasOptions === null
                  ? '预置组读取失败；保留当前绑定，保存不受影响。'
                  : aliasOptions !== undefined && aliasOptions.length === 0
                    ? '还没有预置上游组。'
                    : undefined
              }
            >
              <SelectMenu
                ariaLabel="关联上游"
                value={alias}
                onChange={(value) => {
                  aliasManuallyChanged.current = true;
                  setAlias(value);
                  setDirty(true);
                }}
                placeholder={aliasOptions === undefined ? '读取预置组…' : '未关联'}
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
          autoOpenImport={isNew && Boolean(activeAlias)}
          onUpdate={updateRow}
          onAdd={addRow}
          onRemove={removeRow}
        />

        {formError !== null ? <FeedbackBanner tone="danger">{formError}</FeedbackBanner> : null}
        <ErrorBanner error={error} />
      </fieldset>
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
  const [metrics, setMetrics] = useState({
    overlap: 0,
    slotWidth: 0,
    peekWidth: 0,
    focusWidth: 0,
  });
  const slotRef = useRef<HTMLDivElement>(null);
  const boxRef = useRef<HTMLDivElement>(null);

  useLayoutEffect(() => {
    const slot = slotRef.current;
    const box = boxRef.current;
    if (!slot || !box) return;

    const measure = () => {
      const slotWidth = slot.clientWidth;
      const tokens = box.querySelectorAll<HTMLElement>('.reasoning-token');
      if (slotWidth <= 0) return;
      let sumWidths = 0;
      for (const token of tokens) sumWidths += token.offsetWidth;
      const gap = 4;
      const paddingX = 14;
      const natural = tokens.length > 0 ? sumWidths + gap * (tokens.length - 1) : 0;
      const available = slotWidth - paddingX - 18;
      const overlap =
        tokens.length <= 1 || natural <= available
          ? 0
          : Math.min(34, Math.ceil((natural - available) / (tokens.length - 1)));
      const peekWidth =
        overlap > 4
          ? Math.min(360, Math.max(slotWidth, natural - overlap * (tokens.length - 2) + paddingX + 8))
          : slotWidth;
      const focusWidth = Math.min(360, Math.max(slotWidth, natural + paddingX + 68));
      setMetrics((prev) =>
        prev.overlap === overlap &&
        prev.slotWidth === slotWidth &&
        prev.peekWidth === peekWidth &&
        prev.focusWidth === focusWidth
          ? prev
          : { overlap, slotWidth, peekWidth, focusWidth },
      );
    };

    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(slot);
    return () => observer.disconnect();
  }, [value]);

  const stacked = metrics.overlap > 4;
  const styleVars =
    metrics.slotWidth > 0
      ? ({
          '--reasoning-overlap': metrics.overlap > 0 ? `-${metrics.overlap}px` : '0px',
          '--reasoning-collapsed-w': `${metrics.slotWidth}px`,
          '--reasoning-peek-w': `${metrics.peekWidth}px`,
          '--reasoning-focus-w': `${metrics.focusWidth}px`,
        } as CSSProperties)
      : undefined;

  function commit() {
    const level = draft.trim();
    if (level !== '' && !value.includes(level)) onChange(sortReasoningLevels([...value, level]));
    setDraft('');
  }
  return (
    <div ref={slotRef} className="reasoning-input-slot">
      <div
        ref={boxRef}
        className={`reasoning-input${stacked ? ' is-stacked' : ''}`}
        style={styleVars}
      >
        {value.map((level, index) => (
          <span
            className="chip reasoning-token"
            key={`${level}-${index}`}
            style={{ zIndex: index + 1 }}
          >
            <span className="reasoning-token-label">{level}</span>
            <button
              type="button"
              className="reasoning-token-remove"
              aria-label={`移除思考等级 ${level}`}
              onClick={() => onChange(value.filter((item) => item !== level))}
            >
              <Icon name="x" size={10} />
            </button>
          </span>
        ))}
        <input
          aria-label="思考等级"
          value={draft}
          placeholder={value.length === 0 ? '回车添加' : ''}
          className="reasoning-text-input"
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
    </div>
  );
}

function ModelRowsEditor({
  rows,
  alias,
  autoOpenImport = false,
  disabled,
  onUpdate,
  onAdd,
  onRemove,
}: {
  rows: ModelEntryRow[];
  /** profile 关联的预置上游组：导入名单默认取它，null = 协议默认槽。 */
  alias: string | null;
  autoOpenImport?: boolean;
  disabled: boolean;
  onUpdate: (index: number, patch: Partial<ModelEntryRow>) => void;
  onAdd: (seed?: Partial<Omit<ModelEntryRow, 'key'>>) => void;
  onRemove: (index: number) => void;
}) {
  const [protocol, setProtocol] = useState<GatewayProtocol>('responses');
  const [group, setGroup] = useState(alias ?? '');
  const [source, setSource] = useState<{ alias: string; protocol: GatewayProtocol } | null>(null);
  const [importOpen, setImportOpen] = useState(autoOpenImport);
  const autoOpenedRef = useRef(autoOpenImport);
  useEffect(() => {
    if (autoOpenImport && !autoOpenedRef.current) {
      autoOpenedRef.current = true;
      setImportOpen(true);
    }
  }, [autoOpenImport]);
  useEffect(() => {
    setGroup(alias ?? '');
    setSource(null);
  }, [alias]);

  const protocolUpstreams = useQuery({
    queryKey: KEY.protocolUpstreams(protocol),
    queryFn: () => withNetworkGuard(() => gatewayUpstreams(protocol)),
    staleTime: 15_000,
    enabled: importOpen,
  });
  const modelsQuery = useQuery({
    queryKey: KEY.upstreamModels(source?.alias ?? '', source?.protocol ?? 'responses'),
    queryFn: async () => {
      const result = await withNetworkGuard(() =>
        listUpstreamModels(source?.alias || undefined, source?.protocol),
      );
      return [...new Set(result.models.map((model) => model.id))];
    },
    enabled: importOpen && source !== null,
  });

  const modelIds = source === null ? [] : (modelsQuery.data ?? []);
  const unaddedModels = modelIds.filter((model) => !rows.some((row) => row.model.trim() === model));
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
      title={
        <span className="row" style={{ gap: 8 }}>
          <span>模型映射</span>
          <span className="chip">{rows.length} 项</span>
        </span>
      }
      actions={
        <button
          type="button"
          className={`btn btn-small${importOpen ? ' is-active' : ''}`}
          aria-expanded={importOpen}
          onClick={() => setImportOpen((open) => !open)}
        >
          <Icon name="download" size={14} /> 从上游导入
        </button>
      }
    >
      <div className="stack">
        {importOpen ? (
          <div className="catalog-import-tray stack-sm">
            <div className="catalog-import-bar">
              <div className="row" style={{ gap: 8, flex: 1 }}>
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
                  className="btn btn-primary btn-small"
                  disabled={modelsQuery.isFetching}
                  onClick={() => setSource({ alias: group, protocol })}
                >
                  <Icon name={modelsQuery.isFetching ? 'spinner' : 'download'} size={13} className={modelsQuery.isFetching ? 'spin' : undefined} />
                  {modelsQuery.isFetching ? '拉取中…' : '拉取名单'}
                </button>
                {unaddedModels.length > 1 ? (
                  <button
                    type="button"
                    className="btn btn-ghost btn-small"
                    disabled={disabled}
                    onClick={() => {
                      for (const model of unaddedModels) onAdd({ displayName: model, model });
                    }}
                  >
                    <Icon name="plus" size={13} /> 全部添加（{unaddedModels.length}）
                  </button>
                ) : null}
              </div>
              <Tooltip content="收起上游导入">
                <button
                  type="button"
                  className="btn btn-ghost btn-icon-only btn-small"
                  aria-label="收起上游导入"
                  onClick={() => setImportOpen(false)}
                >
                  <Icon name="x" size={14} />
                </button>
              </Tooltip>
            </div>
            <ErrorBanner error={protocolUpstreams.error} />
            <ErrorBanner error={modelsQuery.error} />
            {modelIds.length > 0 ? (
              <div className="cap-chip-grid config-chips" style={{ maxHeight: 196, overflowY: 'auto' }}>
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
              <p className="muted small">当前上游未返回可用模型。</p>
            ) : null}
          </div>
        ) : null}

        <div className="catalog-model-table">
          {rows.length > 0 ? (
            <>
              <div className="catalog-model-head" aria-hidden="true">
                <span>菜单显示名</span>
                <span>实际请求模型</span>
                <span>上下文</span>
                <span>思考等级声明</span>
                <span>默认思考</span>
                <span className="catalog-col-center">图片</span>
                <span />
              </div>
              {rows.map((row, index) => (
                <div
                  className="catalog-model-row"
                  key={row.key}
                  role="group"
                  aria-label={`模型映射 ${index + 1}`}
                >
                  <div className="catalog-row-mobile-head">
                    <span className="muted small mono">模型 #{index + 1}</span>
                  </div>
                  <div className="catalog-cell" data-label="菜单显示名">
                    <input
                      className="input"
                      aria-label="菜单显示名"
                      placeholder="显示名称"
                      value={row.displayName}
                      onChange={(event) => onUpdate(index, { displayName: event.target.value })}
                    />
                  </div>
                  <div className="catalog-cell" data-label="实际请求模型">
                    <input
                      className="input mono"
                      aria-label="实际请求模型"
                      placeholder="例如 gpt-5.3-codex"
                      value={row.model}
                      onChange={(event) => onUpdate(index, { model: event.target.value })}
                    />
                  </div>
                  <div className="catalog-cell catalog-cell-ctx" data-label="上下文">
                    <input
                      className="input mono"
                      aria-label="上下文窗口"
                      placeholder="400k"
                      value={row.contextWindow}
                      onChange={(event) => onUpdate(index, { contextWindow: event.target.value })}
                    />
                  </div>
                  <div className="catalog-cell catalog-cell-reasoning" data-label="思考等级声明">
                    <ReasoningInput
                      value={row.reasoningLevels}
                      onChange={(reasoningLevels) => onUpdate(index, { reasoningLevels })}
                      onEdit={() => onUpdate(index, {})}
                    />
                  </div>
                  <div className="catalog-cell catalog-cell-default" data-label="默认思考">
                    <SelectMenu
                      ariaLabel="默认思考等级"
                      className="catalog-reasoning-select"
                      popupClassName="picker-popup-compact"
                      value={row.defaultReasoning}
                      disabled={disabled}
                      onChange={(value) => onUpdate(index, { defaultReasoning: value })}
                      options={[
                        { value: '', label: '未设置' },
                        ...row.reasoningLevels.map((level) => ({ value: level, label: level })),
                      ]}
                    />
                  </div>
                  <Tooltip
                    content={row.supportsImages ? '支持图片输入（已开启）' : '支持图片输入（未开启）'}
                  >
                    <label
                      className={`catalog-image-toggle${row.supportsImages ? ' is-checked' : ''}`}
                    >
                      <input
                        type="checkbox"
                        className="sr-only"
                        checked={row.supportsImages}
                        disabled={disabled}
                        onChange={(event) => onUpdate(index, { supportsImages: event.target.checked })}
                      />
                      <Icon name="image" size={15} weight={row.supportsImages ? 'duotone' : 'regular'} />
                      <span className="catalog-image-toggle-text">支持图片输入</span>
                    </label>
                  </Tooltip>
                  <Tooltip content="删除模型">
                    <button
                      type="button"
                      className="btn btn-danger-ghost btn-icon-only btn-small catalog-row-remove"
                      onClick={() => onRemove(index)}
                      aria-label={`删除模型 ${row.model || '空白条目'}`}
                    >
                      <Icon name="trash" size={14} />
                    </button>
                  </Tooltip>
                </div>
              ))}
            </>
          ) : (
            <div className="catalog-model-empty">
              <span className="muted small">暂无模型条目，点击下方添加或从上游导入。</span>
            </div>
          )}
          <button
            type="button"
            className="catalog-add-row"
            disabled={disabled}
            onClick={() => onAdd()}
          >
            <Icon name="plus" size={14} />
            <span>添加模型</span>
          </button>
        </div>
      </div>
    </SectionCard>
  );
}
