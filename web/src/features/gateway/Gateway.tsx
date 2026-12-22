import { useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import type { GatewayProtocol, Schemas } from '@/api/client';
import { withNetworkGuard } from '@/api/client';
import {
  activateGatewayProtocolUpstream,
  getGatewayOverview,
  listUpstreamModels,
  updateGatewayProtocolConfig,
} from './api';
import { StatusBadge } from '@/components/Badge';
import { CopyButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { FormField, PasswordInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { Field, PageHeader, PageShell } from '@/components/Layout';
import { Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { GatewayUpstreamsTab } from './GatewayUpstreamGroups';
import type { GatewayConfigView, GatewayGroup, GatewayProtocolOverview } from './gateway-helpers';
import {
  PROTOCOLS,
  PROTOCOL_LABEL,
  gatewayKeys,
  isUnknownWrite,
  normalizeOrigin,
  useGatewayOverview,
  validateOrigin,
} from './gateway-helpers';

type Tab = 'routes' | 'upstreams';

const TABS: Array<{ key: Tab; label: string }> = [
  { key: 'routes', label: '协议路由' },
  { key: 'upstreams', label: '上游预设' },
];

export default function Gateway() {
  const [params, setParams] = useSearchParams();
  const tab = tabFrom(params.get('tab'));

  function selectTab(next: Tab) {
    const nextParams = new URLSearchParams(params);
    if (next === 'routes') nextParams.delete('tab');
    else nextParams.set('tab', next);
    setParams(nextParams, { replace: true });
  }

  return (
    <PageShell>
      <PageHeader
        title="模型网关"
        subtitle="集中配置平台模型供应商与 API 密钥，为全员常驻环境提供统一模型访问入口。"
      />
      <div className="tabs" role="tablist" aria-label="模型网关">
        {TABS.map((item) => (
          <button
            key={item.key}
            type="button"
            role="tab"
            id={`gateway-tab-${item.key}`}
            aria-selected={tab === item.key}
            aria-controls="gateway-panel"
            className={`tab${tab === item.key ? ' active' : ''}`}
            onClick={() => selectTab(item.key)}
          >
            {item.label}
          </button>
        ))}
      </div>
      <div role="tabpanel" id="gateway-panel" aria-labelledby={`gateway-tab-${tab}`}>
        {tab === 'routes' ? <RoutesTab onOpenUpstreams={() => selectTab('upstreams')} /> : <GatewayUpstreamsTab />}
      </div>
    </PageShell>
  );
}

function tabFrom(value: string | null): Tab {
  return value === 'upstreams' ? value : 'routes';
}

function RoutesTab({ onOpenUpstreams }: { onOpenUpstreams: () => void }) {
  const overviewQuery = useGatewayOverview();
  const overview = overviewQuery.data;
  const noGroups = overview !== undefined && overview.groups.length === 0;

  return (
    <div className="stack">
      <ErrorBanner error={overviewQuery.error} />
      {noGroups ? (
        <div className="env-inline-helper">
          <span className="small">
            还没有上游预设。建议先在「上游预设」创建供应商地址与 API Key，再回到这里一键设为生效；也可直接点右侧「手动覆盖」临时填写。
          </span>
          <button type="button" className="btn btn-small" onClick={onOpenUpstreams}>
            前往上游预设
          </button>
        </div>
      ) : null}
      <div className="table-wrap">
        <table className="table">
          <thead>
            <tr>
              <th>协议</th>
              <th>上游预设</th>
              <th>上游地址</th>
              <th>Key 指纹</th>
              <th>目录状态</th>
              <th className="col-actions" aria-label="操作" />
            </tr>
          </thead>
          <tbody>
            {PROTOCOLS.map((protocol) => (
              <ProtocolRow
                key={protocol}
                protocol={protocol}
                slot={overview?.protocols[protocol]}
                groups={overview?.groups ?? []}
                groupsReady={overview !== undefined}
                isPending={overviewQuery.isPending}
                isError={overviewQuery.isError}
                onRetry={() => void overviewQuery.refetch()}
              />
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}

function ProtocolRow({
  protocol,
  slot,
  groups,
  groupsReady,
  isPending,
  isError,
  onRetry,
}: {
  protocol: GatewayProtocol;
  slot?: GatewayProtocolOverview;
  groups: GatewayGroup[];
  groupsReady: boolean;
  isPending: boolean;
  isError: boolean;
  onRetry: () => void;
}) {
  const toast = useToast();
  const [editing, setEditing] = useState(false);
  const [activating, setActivating] = useState(false);
  const config = slot?.config;
  const label = PROTOCOL_LABEL[protocol];
  const fingerprint = config?.apiKey.configured ? config.apiKey.fingerprint : null;
  const configured = !!config?.upstreamBaseURL && !!config.apiKey.configured;
  const activeAlias = slot?.activeAlias ?? null;
  const matchedActiveAlias =
    activeAlias !== null && groups.some((group) => group.alias === activeAlias) ? activeAlias : '';

  const health = useQuery({
    queryKey: ['gateway', 'protocol-models', protocol, config?.generation],
    queryFn: () => withNetworkGuard(() => listUpstreamModels(undefined, protocol)),
    enabled: false,
    retry: false,
  });

  return (
    <>
      <tr>
        <td style={{ whiteSpace: 'nowrap', fontWeight: 500 }}>{label}</td>
        {isPending && config === undefined ? (
          <td colSpan={5}>
            <span className="muted">读取中…</span>
          </td>
        ) : isError && config === undefined ? (
          <td colSpan={5}>
            <span className="row" style={{ gap: 8, color: 'var(--danger)', fontSize: 'var(--text-xs)' }}>
              <span>配置读取失败</span>
              <button
                type="button"
                className="btn btn-ghost btn-small"
                onClick={onRetry}
              >
                重试
              </button>
            </span>
          </td>
        ) : (
          <>
            <td style={{ whiteSpace: 'nowrap' }}>
              {matchedActiveAlias ? (
                <span className="chip mono">{matchedActiveAlias}</span>
              ) : configured ? (
                <span className="muted small">自定义覆盖</span>
              ) : (
                <span className="muted">—</span>
              )}
            </td>
            <td style={{ maxWidth: 220 }}>
              {config !== undefined && config.upstreamBaseURL !== '' ? (
                <span
                  className="mono"
                  title={config.upstreamBaseURL}
                  style={{ display: 'block', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                >
                  {config.upstreamBaseURL}
                </span>
              ) : (
                <span className="muted">未配置</span>
              )}
            </td>
            <td style={{ whiteSpace: 'nowrap' }}>
              {fingerprint !== null ? (
                <span className="row" style={{ flexWrap: 'nowrap', gap: 4, whiteSpace: 'nowrap' }}>
                  <span className="mono">{fingerprint}</span>
                  <CopyButton value={fingerprint} label="复制 key 指纹" />
                </span>
              ) : (
                <span className="muted">—</span>
              )}
            </td>
            <td style={{ whiteSpace: 'nowrap' }}>
              <div
                className="row"
                style={{ flexWrap: 'nowrap', gap: 8, whiteSpace: 'nowrap' }}
                title={health.error instanceof Error ? health.error.message : '模型目录探测结果，不代表推理调用成功'}
              >
                {health.isSuccess && configured ? (
                  <span className="badge badge-ok">
                    <span className="badge-dot" aria-hidden="true" />
                    目录可达
                  </span>
                ) : !configured ? (
                  <StatusBadge value="未配置" />
                ) : health.isFetching ? (
                  <StatusBadge value="probing" />
                ) : health.isError ? (
                  <span className="badge badge-error">
                    <span className="badge-dot" aria-hidden="true" />
                    探测失败
                  </span>
                ) : (
                  <StatusBadge value="待探测" />
                )}
                {health.isSuccess ? <small className="muted">{health.data.models.length} 个模型</small> : null}
                {configured ? (
                  <button
                    type="button"
                    className="btn btn-ghost btn-small"
                    disabled={health.isFetching}
                    onClick={() => void health.refetch()}
                  >
                    探测
                  </button>
                ) : null}
              </div>
            </td>
            <td className="col-actions">
              <div className="table-actions">
                <button
                  type="button"
                  className="btn btn-small"
                  onClick={() => setActivating(true)}
                  disabled={config === undefined || !groupsReady || groups.length === 0}
                  title={groupsReady && groups.length === 0 ? '先在上游预设中创建预设' : undefined}
                >
                  <Icon name="network" size={14} /> 选择预设
                </button>
                <button
                  type="button"
                  className="btn btn-ghost btn-small"
                  onClick={() => setEditing(true)}
                  disabled={config === undefined}
                >
                  手动覆盖
                </button>
              </div>
            </td>
          </>
        )}
      </tr>
      {editing && config !== undefined ? (
        <SlotEditDialog
          protocol={protocol}
          current={config}
          onClose={() => setEditing(false)}
          onSaved={() => {
            setEditing(false);
            toast.success(`已保存 ${label} 上游配置`);
          }}
        />
      ) : null}
      {activating && config !== undefined ? (
        <ActivatePresetDialog
          protocol={protocol}
          groups={groups}
          current={config}
          activeAlias={activeAlias}
          onClose={() => setActivating(false)}
          onSaved={(alias) => {
            setActivating(false);
            toast.success(`已将 ${label} 切换至预设「${alias}」`);
          }}
        />
      ) : null}
    </>
  );
}

function SlotEditDialog({
  protocol,
  current,
  onClose,
  onSaved,
}: {
  protocol: GatewayProtocol;
  current: GatewayConfigView;
  onClose: () => void;
  onSaved: () => void;
}) {
  const queryClient = useQueryClient();
  const [baseURLDraft, setBaseURLDraft] = useState<string | null>(null);
  const baseURL = baseURLDraft ?? current.upstreamBaseURL;
  const [apiKey, setApiKey] = useState('');
  const [formError, setFormError] = useState<string | null>(null);
  const [compare, setCompare] = useState<GatewayConfigView | null>(null);
  const [readError, setReadError] = useState<unknown>(null);
  const [reading, setReading] = useState(false);
  const label = PROTOCOL_LABEL[protocol];
  const baseChanged = normalizeOrigin(baseURL) !== current.upstreamBaseURL;
  const dirty = baseChanged || apiKey.trim() !== '';
  const mutation = useMutation({
    mutationFn: (request: Schemas['GatewayConfigUpdate']) => updateGatewayProtocolConfig(protocol, request),
    onSuccess: (next) => {
      queryClient.setQueryData<Schemas['GatewayOverview']>(gatewayKeys.overview, (current) =>
        current
          ? {
              ...current,
              protocols: {
                ...current.protocols,
                [protocol]: { ...current.protocols[protocol], config: next },
              },
            }
          : current,
      );
      void queryClient.invalidateQueries({ queryKey: ['gateway'] });
      void queryClient.invalidateQueries({ queryKey: ['provided'] });
      setApiKey('');
      onSaved();
    },
  });
  const dismiss = () => {
    if (!mutation.isPending) onClose();
  };

  function submit() {
    if (mutation.isPending) return;
    setFormError(null);
    setReadError(null);
    const nextBaseURL = baseURL.trim();
    const nextAPIKey = apiKey.trim();
    if (!dirty) {
      setFormError('没有需要保存的改动。');
      return;
    }
    if (current.upstreamBaseURL === '' && nextBaseURL === '') {
      setFormError('首次配置需要填写上游地址。');
      return;
    }
    if (!current.apiKey.configured && nextAPIKey === '') {
      setFormError('首次配置需要填写 API key。');
      return;
    }
    if (baseChanged) {
      const invalid = validateOrigin(nextBaseURL);
      if (invalid !== null) {
        setFormError(invalid);
        return;
      }
    }
    const request: Schemas['GatewayConfigUpdate'] = {};
    if (baseChanged) request.upstreamBaseURL = nextBaseURL;
    if (nextAPIKey !== '') request.apiKey = nextAPIKey;
    mutation.mutate(request);
  }

  async function readCurrent() {
    if (reading) return;
    setReading(true);
    setReadError(null);
    try {
      const next = await queryClient.fetchQuery({
        queryKey: gatewayKeys.overview,
        queryFn: getGatewayOverview,
        staleTime: 0,
      });
      setCompare(next.protocols[protocol].config);
    } catch (error) {
      setReadError(error);
    } finally {
      setReading(false);
    }
  }

  return (
    <Dialog title={`手动覆盖 ${label} 上游`} onDismiss={dismiss} dismissDisabled={mutation.isPending}>
      <fieldset
        className="stack"
        disabled={mutation.isPending}
        style={{ border: 0, padding: 0, margin: 0, minWidth: 0 }}
      >
        <FormField label="上游地址" htmlFor="gateway-slot-base-url">
          <input
            id="gateway-slot-base-url"
            className="mono"
            value={baseURL}
            onChange={(event) => {
              setBaseURLDraft(event.target.value);
              setFormError(null);
            }}
            autoComplete="off"
            spellCheck={false}
          />
        </FormField>
        <div
          style={{
            display: 'grid',
            gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))',
            gap: 'var(--space-4)',
            alignItems: 'start',
          }}
        >
          <FormField label="API key" htmlFor="gateway-slot-api-key" hint="留空不修改，写入后不回显。">
            <PasswordInput
              id="gateway-slot-api-key"
              value={apiKey}
              onChange={(event) => {
                setApiKey(event.target.value);
                setFormError(null);
              }}
              autoComplete="new-password"
              disabled={mutation.isPending}
            />
          </FormField>
          <Field label="当前 key">
            <span className="muted mono">
              {current.apiKey.configured ? (current.apiKey.fingerprint ?? '—') : '未配置'}
            </span>
          </Field>
        </div>
        <p className="form-hint">直接覆盖 {label} 的当前上游配置；不会修改已保存的上游预设。</p>
        {formError !== null ? <FeedbackBanner tone="danger">{formError}</FeedbackBanner> : null}
        <ErrorBanner error={mutation.error} />
        {isUnknownWrite(mutation.error) ? (
          <div className="card-subtle stack-sm">
            <div>
              <button
                type="button"
                className="btn btn-primary btn-small"
                onClick={() => void readCurrent()}
                disabled={reading}
              >
                <Icon name="refresh" size={14} className={reading ? 'spin' : undefined} /> 读取当前配置
              </button>
            </div>
            <ErrorBanner error={readError} />
            {compare !== null ? (
              <div className="gateway-compare">
                <div className="gateway-compare-box">
                  <span className="field-label">当前生效</span>
                  <Field label="当前地址">
                    <span className="mono">{compare.upstreamBaseURL || '未配置'}</span>
                  </Field>
                  <Field label="当前 key 指纹">
                    <span className="mono">{compare.apiKey.fingerprint ?? '未配置'}</span>
                  </Field>
                  <Field label="当前 generation">
                    <span className="mono">{compare.generation}</span>
                  </Field>
                </div>
                <div className="gateway-compare-box">
                  <span className="field-label">当前草稿</span>
                  <Field label="草稿地址">
                    <span className="mono">{baseURL.trim() || '未配置'}</span>
                  </Field>
                  <Field label="草稿 key">
                    <span>{apiKey.trim() !== '' ? '新 key（不回显）' : '不修改'}</span>
                  </Field>
                </div>
              </div>
            ) : null}
          </div>
        ) : null}
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={dismiss} disabled={mutation.isPending}>
            取消
          </button>
          <button
            type="button"
            className={isUnknownWrite(mutation.error) ? 'btn' : 'btn btn-primary'}
            onClick={submit}
            disabled={mutation.isPending || !dirty || (isUnknownWrite(mutation.error) && !compare)}
          >
            {mutation.isPending ? '保存中…' : '保存'}
          </button>
        </div>
      </fieldset>
    </Dialog>
  );
}

function ActivatePresetDialog({
  protocol,
  groups,
  current,
  activeAlias,
  onClose,
  onSaved,
}: {
  protocol: GatewayProtocol;
  groups: GatewayGroup[];
  current: GatewayConfigView;
  activeAlias: string | null;
  onClose: () => void;
  onSaved: (alias: string) => void;
}) {
  const queryClient = useQueryClient();
  const label = PROTOCOL_LABEL[protocol];
  const [alias, setAlias] = useState(
    activeAlias !== null && groups.some((group) => group.alias === activeAlias) ? activeAlias : (groups[0]?.alias ?? ''),
  );
  const [compare, setCompare] = useState<{ config: GatewayConfigView; activeAlias: string | null } | null>(null);
  const [readError, setReadError] = useState<unknown>(null);
  const [reading, setReading] = useState(false);
  const selected = groups.find((group) => group.alias === alias) ?? null;
  const mutation = useMutation({
    mutationFn: (nextAlias: string) => activateGatewayProtocolUpstream(protocol, nextAlias),
    onSuccess: (next, nextAlias) => {
      queryClient.setQueryData<Schemas['GatewayOverview']>(gatewayKeys.overview, (current) =>
        current
          ? {
              ...current,
              protocols: {
                ...current.protocols,
                [protocol]: { config: next, activeAlias: nextAlias },
              },
            }
          : current,
      );
      void queryClient.invalidateQueries({ queryKey: ['gateway'] });
      void queryClient.invalidateQueries({ queryKey: ['provided'] });
      onSaved(nextAlias);
    },
  });

  async function readCurrent() {
    if (reading) return;
    setReading(true);
    setReadError(null);
    try {
      const next = await queryClient.fetchQuery({
        queryKey: gatewayKeys.overview,
        queryFn: getGatewayOverview,
        staleTime: 0,
      });
      const slot = next.protocols[protocol];
      setCompare({ config: slot.config, activeAlias: slot.activeAlias ?? null });
    } catch (error) {
      setReadError(error);
    } finally {
      setReading(false);
    }
  }

  return (
    <Dialog title={`选择 ${label} 上游预设`} onDismiss={onClose} dismissDisabled={mutation.isPending}>
      <div className="stack">
        <FormField label="目标预设">
          <SelectMenu
            ariaLabel="选择上游预设"
            value={alias}
            placeholder="选择目标预设"
            options={groups.map((group) => ({
              value: group.alias,
              label: <span className="mono">{group.alias}</span>,
              triggerLabel: group.alias,
              note: `${group.baseURL} · ${group.keyFingerprint}`,
            }))}
            onChange={setAlias}
            disabled={mutation.isPending}
          />
        </FormField>
        <div className="table-wrap">
          <table className="table" aria-label="上游切换对比">
            <thead>
              <tr>
                <th>配置</th>
                <th>当前</th>
                <th>切换后</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td>上游预设</td>
                <td className="mono">{activeAlias ?? '未匹配'}</td>
                <td className="mono">{selected?.alias ?? '待选择'}</td>
              </tr>
              <tr>
                <td>上游地址</td>
                <td className="mono">{current.upstreamBaseURL || '未配置'}</td>
                <td className="mono">{selected?.baseURL ?? '—'}</td>
              </tr>
              <tr>
                <td>Key 指纹</td>
                <td className="mono">{current.apiKey.fingerprint ?? '—'}</td>
                <td className="mono">{selected?.keyFingerprint ?? '—'}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <ErrorBanner error={mutation.error} />
        {isUnknownWrite(mutation.error) ? (
          <div className="card-subtle stack-sm">
            <div>
              <button
                type="button"
                className="btn btn-primary btn-small"
                onClick={() => void readCurrent()}
                disabled={reading}
              >
                <Icon name="refresh" size={14} className={reading ? 'spin' : undefined} /> 读取当前配置
              </button>
            </div>
            <ErrorBanner error={readError} />
            {compare !== null ? (
              <div className="kv-grid">
                <Field label="当前生效预设"><span className="mono">{compare.activeAlias ?? '未匹配'}</span></Field>
                <Field label="当前地址"><span className="mono">{compare.config.upstreamBaseURL || '未配置'}</span></Field>
                <Field label="当前 key 指纹"><span className="mono">{compare.config.apiKey.fingerprint ?? '未配置'}</span></Field>
                <Field label="当前 generation"><span className="mono">{compare.config.generation}</span></Field>
              </div>
            ) : null}
          </div>
        ) : null}
        <div className="dialog-actions">
          <button type="button" className="btn" onClick={onClose} disabled={mutation.isPending}>
            取消
          </button>
          <button
            type="button"
            className={isUnknownWrite(mutation.error) ? 'btn' : 'btn btn-primary'}
            onClick={() => mutation.mutate(alias)}
            disabled={
              mutation.isPending ||
              selected === null ||
              alias === activeAlias ||
              (isUnknownWrite(mutation.error) && !compare)
            }
          >
            {mutation.isPending ? '切换中…' : alias === activeAlias ? '当前生效' : '设为生效'}
          </button>
        </div>
      </div>
    </Dialog>
  );
}
