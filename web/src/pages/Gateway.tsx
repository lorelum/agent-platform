import { useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { useIsFetching, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import type { GatewayProtocol, Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import {
  activateGatewayProtocolUpstream,
  gatewayHealth,
  gatewayProtocolConfig,
  gatewayProtocolUpstreams,
  probeGateway,
  updateGatewayProtocolConfig,
} from '../api/endpoints';
import {
  CopyButton,
  Dialog,
  ErrorBanner,
  Field,
  Icon,
  InfoBanner,
  Loading,
  SelectMenu,
  StatusBadge,
} from '../ui';
import { GatewayUpstreamsTab } from './GatewayUpstreamGroups';
import type { GatewayConfigView, GatewayGroup } from './gateway-helpers';
import {
  PROTOCOLS,
  PROTOCOL_LABEL,
  gatewayKeys,
  isUnknownWrite,
  normalizeOrigin,
  useGatewayGroups,
  useProtocolConfig,
  useProtocolUpstreams,
  validateOrigin,
} from './gateway-helpers';
import './gateway.css';

type Tab = 'routes' | 'upstreams' | 'diagnostics';

const TABS: Array<{ key: Tab; label: string }> = [
  { key: 'routes', label: '协议路由' },
  { key: 'upstreams', label: '上游组' },
  { key: 'diagnostics', label: '诊断' },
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
    <div className="page">
      <div className="page-head">
        <div>
          <h1>模型网关</h1>
        </div>
      </div>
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
        {tab === 'routes' ? (
          <RoutesTab />
        ) : tab === 'upstreams' ? (
          <GatewayUpstreamsTab />
        ) : (
          <DiagnosticsTab />
        )}
      </div>
    </div>
  );
}

function tabFrom(value: string | null): Tab {
  return value === 'upstreams' || value === 'diagnostics' ? value : 'routes';
}

function RoutesTab() {
  const queryClient = useQueryClient();
  const groupsQuery = useGatewayGroups();
  const fetching = useIsFetching({ queryKey: ['gateway'] }) > 0;
  const [notice, setNotice] = useState<string | null>(null);

  return (
    <div className="stack">
      <div className="gateway-toolbar">
        <button
          type="button"
          className="btn btn-ghost btn-icon-only btn-refresh gateway-toolbar-end"
          aria-label="刷新网关配置"
          title="刷新网关配置"
          onClick={() => void queryClient.invalidateQueries({ queryKey: ['gateway'] })}
          disabled={fetching}
        >
          <Icon name="refresh" size={14} className={fetching ? 'spin' : undefined} />
        </button>
      </div>
      {notice !== null ? <InfoBanner title={notice} /> : null}
      <ErrorBanner error={groupsQuery.error} />
      <div className="table-scroll">
        <table className="table gateway-routes">
          <thead>
            <tr>
              <th>协议</th>
              <th>默认上游</th>
              <th>Key 指纹</th>
              <th>生效组</th>
              <th aria-label="操作" />
            </tr>
          </thead>
          <tbody>
            {PROTOCOLS.map((protocol) => (
              <ProtocolRow
                key={protocol}
                protocol={protocol}
                groups={groupsQuery.data?.groups ?? []}
                groupsReady={groupsQuery.data !== undefined}
                onNotice={setNotice}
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
  groups,
  groupsReady,
  onNotice,
}: {
  protocol: GatewayProtocol;
  groups: GatewayGroup[];
  groupsReady: boolean;
  onNotice: (message: string) => void;
}) {
  const configQuery = useProtocolConfig(protocol);
  const upstreamsQuery = useProtocolUpstreams(protocol);
  const [editing, setEditing] = useState(false);
  const [activating, setActivating] = useState(false);
  const config = configQuery.data;
  const label = PROTOCOL_LABEL[protocol];
  const fingerprint = config?.apiKey.configured ? config.apiKey.fingerprint : null;

  return (
    <>
      <tr>
        <td>
          <span className="gateway-protocol">{label}</span>
        </td>
        {configQuery.isPending && config === undefined ? (
          <td colSpan={4}>
            <span className="muted">读取中…</span>
          </td>
        ) : configQuery.isError && config === undefined ? (
          <td colSpan={4}>
            <span className="gateway-row-error">
              <span>配置读取失败</span>
              <button
                type="button"
                className="btn btn-ghost btn-small"
                onClick={() => void configQuery.refetch()}
              >
                重试
              </button>
            </span>
          </td>
        ) : (
          <>
            <td>
              {config !== undefined && config.upstreamBaseURL !== '' ? (
                <span className="mono gateway-address">{config.upstreamBaseURL}</span>
              ) : (
                <span className="muted">未配置</span>
              )}
            </td>
            <td>
              {fingerprint !== null ? (
                <span className="gateway-fingerprint">
                  <span className="mono">{fingerprint}</span>
                  <CopyButton value={fingerprint} label="复制 key 指纹" />
                </span>
              ) : (
                <span className="muted">—</span>
              )}
            </td>
            <td>
              {upstreamsQuery.isPending && upstreamsQuery.data === undefined ? (
                <span className="muted">读取中…</span>
              ) : upstreamsQuery.isError && upstreamsQuery.data === undefined ? (
                <span className="gateway-row-error">
                  <span>读取失败</span>
                  <button
                    type="button"
                    className="btn btn-ghost btn-small"
                    onClick={() => void upstreamsQuery.refetch()}
                  >
                    重试
                  </button>
                </span>
              ) : upstreamsQuery.data?.activeAlias ? (
                <span className="mono">{upstreamsQuery.data.activeAlias}</span>
              ) : (
                <span className="muted">无法唯一确定</span>
              )}
            </td>
            <td className="table-actions">
              <div className="row gateway-actions">
                <button
                  type="button"
                  className="btn btn-ghost btn-small"
                  onClick={() => setEditing(true)}
                  disabled={config === undefined}
                >
                  直接编辑
                </button>
                <button
                  type="button"
                  className="btn btn-soft btn-small"
                  onClick={() => setActivating(true)}
                  disabled={config === undefined || !groupsReady || groups.length === 0}
                  title={groupsReady && groups.length === 0 ? '先在上游组中创建预置组' : undefined}
                >
                  选择预置组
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
            onNotice(`已保存 ${label} 默认槽`);
          }}
        />
      ) : null}
      {activating && config !== undefined ? (
        <ActivateDialog
          protocol={protocol}
          groups={groups}
          current={config}
          activeAlias={upstreamsQuery.data?.activeAlias ?? null}
          onClose={() => setActivating(false)}
          onSaved={(alias) => {
            setActivating(false);
            onNotice(`已将「${alias}」设为 ${label} 默认槽`);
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
      queryClient.setQueryData(gatewayKeys.config(protocol), next);
      void queryClient.invalidateQueries({ queryKey: ['gateway'] });
      setApiKey('');
      onSaved();
    },
  });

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
        queryKey: gatewayKeys.config(protocol),
        queryFn: () => withNetworkGuard(() => gatewayProtocolConfig(protocol)),
        staleTime: 0,
      });
      setCompare(next);
    } catch (error) {
      setReadError(error);
    } finally {
      setReading(false);
    }
  }

  return (
    <Dialog title={`编辑 ${label} 默认上游`} onDismiss={onClose} dismissDisabled={mutation.isPending} wide>
      <div className="stack">
        <div className="form-grid">
          <label className="form-field span-2">
            <span>上游地址</span>
            <input
              className="mono"
              value={baseURL}
              onChange={(event) => {
                setBaseURLDraft(event.target.value);
                setFormError(null);
              }}
              placeholder="https://api.example.com"
              autoComplete="off"
              spellCheck={false}
            />
          </label>
          <label className="form-field">
            <span>API key</span>
            <input
              type="password"
              value={apiKey}
              onChange={(event) => {
                setApiKey(event.target.value);
                setFormError(null);
              }}
              placeholder="留空则不修改"
              autoComplete="new-password"
            />
            <small>只写不回显。</small>
          </label>
          <div className="form-field">
            <span>当前 key</span>
            <span className="muted mono">
              {current.apiKey.configured ? (current.apiKey.fingerprint ?? '—') : '未配置'}
            </span>
          </div>
        </div>
        <p className="gateway-note">影响 {label} 的全部调用方；写入后不自动回滚。</p>
        {formError !== null ? (
          <div className="banner banner-error" role="alert">
            {formError}
          </div>
        ) : null}
        <ErrorBanner error={mutation.error} />
        {isUnknownWrite(mutation.error) ? (
          <div className="gateway-unknown">
            <button
              type="button"
              className="btn btn-soft btn-small"
              onClick={() => void readCurrent()}
              disabled={reading}
            >
              <Icon name="refresh" size={14} className={reading ? 'spin' : undefined} /> 读取当前配置
            </button>
            <ErrorBanner error={readError} />
            {compare !== null ? (
              <div className="gateway-compare">
                <span>当前地址</span>
                <span className="mono">{compare.upstreamBaseURL || '未配置'}</span>
                <span>草稿地址</span>
                <span className="mono">{baseURL.trim() || '未配置'}</span>
                <span>当前 key 指纹</span>
                <span className="mono">{compare.apiKey.fingerprint ?? '未配置'}</span>
                <span>草稿 key</span>
                <span>{apiKey.trim() !== '' ? '新 key（不回显）' : '不修改'}</span>
                <span>当前 generation</span>
                <span className="mono">{compare.generation}</span>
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
            className="btn btn-primary"
            onClick={submit}
            disabled={mutation.isPending || !dirty}
          >
            {mutation.isPending ? '保存中…' : '保存'}
          </button>
        </div>
      </div>
    </Dialog>
  );
}

function ActivateDialog({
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
    activeAlias !== null && groups.some((group) => group.alias === activeAlias)
      ? activeAlias
      : (groups[0]?.alias ?? ''),
  );
  const [compare, setCompare] = useState<{ config: GatewayConfigView; activeAlias: string | null } | null>(
    null,
  );
  const [readError, setReadError] = useState<unknown>(null);
  const [reading, setReading] = useState(false);
  const selected = groups.find((group) => group.alias === alias) ?? null;
  const mutation = useMutation({
    mutationFn: (nextAlias: string) => activateGatewayProtocolUpstream(protocol, nextAlias),
    onSuccess: (next, nextAlias) => {
      queryClient.setQueryData(gatewayKeys.config(protocol), next);
      void queryClient.invalidateQueries({ queryKey: ['gateway'] });
      onSaved(nextAlias);
    },
  });

  async function readCurrent() {
    if (reading) return;
    setReading(true);
    setReadError(null);
    try {
      const config = await queryClient.fetchQuery({
        queryKey: gatewayKeys.config(protocol),
        queryFn: () => withNetworkGuard(() => gatewayProtocolConfig(protocol)),
        staleTime: 0,
      });
      const upstreams = await queryClient.fetchQuery({
        queryKey: gatewayKeys.upstreams(protocol),
        queryFn: () => withNetworkGuard(() => gatewayProtocolUpstreams(protocol)),
        staleTime: 0,
      });
      setCompare({ config, activeAlias: upstreams.activeAlias });
    } catch (error) {
      setReadError(error);
    } finally {
      setReading(false);
    }
  }

  return (
    <Dialog title={`设置 ${label} 默认槽`} onDismiss={onClose} dismissDisabled={mutation.isPending} wide>
      <div className="stack">
        <div className="form-field">
          <span>预置组</span>
          <SelectMenu
            ariaLabel="选择预置组"
            value={alias}
            options={groups.map((group) => ({
              value: group.alias,
              label: <span className="mono">{group.alias}</span>,
              note: `${group.baseURL} · ${group.keyFingerprint}`,
            }))}
            onChange={setAlias}
            disabled={mutation.isPending}
          />
        </div>
        <div className="field-grid">
          <Field label="当前上游">
            <span className="mono">{current.upstreamBaseURL || '未配置'}</span>
          </Field>
          <Field label="当前 key 指纹">
            <span className="mono">{current.apiKey.fingerprint ?? '—'}</span>
          </Field>
          <Field label="当前生效组">
            <span className="mono">{activeAlias ?? '无法唯一确定'}</span>
          </Field>
          <Field label="切换为">
            <span className="mono">{selected?.baseURL ?? '—'}</span>
          </Field>
          <Field label="新 key 指纹">
            <span className="mono">{selected?.keyFingerprint ?? '—'}</span>
          </Field>
        </div>
        <p className="gateway-note">只影响 {label}；写入后不自动回滚。</p>
        <ErrorBanner error={mutation.error} />
        {isUnknownWrite(mutation.error) ? (
          <div className="gateway-unknown">
            <button
              type="button"
              className="btn btn-soft btn-small"
              onClick={() => void readCurrent()}
              disabled={reading}
            >
              <Icon name="refresh" size={14} className={reading ? 'spin' : undefined} /> 读取当前槽
            </button>
            <ErrorBanner error={readError} />
            {compare !== null ? (
              <div className="gateway-compare">
                <span>当前地址</span>
                <span className="mono">{compare.config.upstreamBaseURL || '未配置'}</span>
                <span>当前 key 指纹</span>
                <span className="mono">{compare.config.apiKey.fingerprint ?? '未配置'}</span>
                <span>当前生效组</span>
                <span className="mono">{compare.activeAlias ?? '无法唯一确定'}</span>
                <span>当前 generation</span>
                <span className="mono">{compare.config.generation}</span>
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
            className="btn btn-primary"
            onClick={() => mutation.mutate(alias)}
            disabled={mutation.isPending || selected === null || alias === activeAlias}
          >
            {mutation.isPending ? '切换中…' : alias === activeAlias ? '当前默认' : '设为默认'}
          </button>
        </div>
      </div>
    </Dialog>
  );
}

function DiagnosticsTab() {
  const queryClient = useQueryClient();
  const healthQuery = useQuery({
    queryKey: gatewayKeys.health,
    queryFn: () => withNetworkGuard(gatewayHealth),
    staleTime: 0,
  });
  const configQuery = useProtocolConfig('responses');
  const upstreamsQuery = useProtocolUpstreams('responses');
  const probe = useMutation({
    mutationFn: () => withNetworkGuard(probeGateway),
    onSuccess: (health) => queryClient.setQueryData(gatewayKeys.health, health),
  });
  const health = healthQuery.data;
  const config = configQuery.data;

  return (
    <div className="stack">
      <section className="card">
        <div className="section-head">
          <div>
            <h3>Responses 默认槽</h3>
            <p>仅覆盖 Responses，不含 Chat Completions / Messages。</p>
          </div>
          <div className="row">
            <button
              type="button"
              className="btn btn-ghost btn-icon-only btn-refresh"
              aria-label="刷新健康状态"
              title="刷新健康状态"
              onClick={() => void healthQuery.refetch()}
              disabled={healthQuery.isFetching}
            >
              <Icon name="refresh" size={14} className={healthQuery.isFetching ? 'spin' : undefined} />
            </button>
            <button
              type="button"
              className="btn btn-primary btn-small"
              onClick={() => probe.mutate()}
              disabled={probe.isPending}
            >
              {probe.isPending ? '探测中…' : '探测'}
            </button>
          </div>
        </div>
        {health === undefined && healthQuery.isPending ? <Loading label="正在读取 Responses 健康" /> : null}
        {health !== undefined ? (
          <div className="stack">
            <div className="gateway-status-line">
              <StatusBadge value={health.status} />
              <span className="muted">{health.cached ? '缓存结果' : '实时结果'}</span>
            </div>
            {health.detail ? <p className="gateway-detail">{health.detail}</p> : null}
            <div className="field-grid">
              <Field label="检查时间">
                <span className="mono">{health.checkedAt}</span>
              </Field>
              <Field label="配置 generation">
                <span className="mono">{health.configGeneration}</span>
              </Field>
            </div>
          </div>
        ) : null}
        {health === undefined && !healthQuery.isPending && healthQuery.error === null ? (
          <p className="muted">暂无健康结果。</p>
        ) : null}
        <ErrorBanner error={healthQuery.error} />
        <ErrorBanner error={probe.error} />
        <p className="gateway-note">探测使用已保存的配置。</p>
      </section>

      <section className="card">
        <div className="section-head">
          <div>
            <h3>已保存配置</h3>
          </div>
        </div>
        {config === undefined && configQuery.isPending ? <Loading label="正在读取配置" /> : null}
        {config !== undefined ? (
          <div className="field-grid">
            <Field label="默认上游">
              <span className="mono">{config.upstreamBaseURL || '未配置'}</span>
            </Field>
            <Field label="Key 指纹">
              {config.apiKey.configured ? (
                <span className="gateway-fingerprint">
                  <span className="mono">{config.apiKey.fingerprint}</span>
                  <CopyButton value={config.apiKey.fingerprint ?? ''} label="复制 key 指纹" />
                </span>
              ) : (
                <span className="muted">未配置</span>
              )}
            </Field>
            <Field label="生效组">
              {upstreamsQuery.isError && upstreamsQuery.data === undefined ? (
                <span className="gateway-row-error">
                  <span>读取失败</span>
                  <button
                    type="button"
                    className="btn btn-ghost btn-small"
                    onClick={() => void upstreamsQuery.refetch()}
                  >
                    重试
                  </button>
                </span>
              ) : (
                <span className="mono">{upstreamsQuery.data?.activeAlias ?? '无法唯一确定'}</span>
              )}
            </Field>
            <Field label="generation">
              <span className="mono">{config.generation}</span>
            </Field>
            <Field label="已发布版本">
              <span className="mono">{config.confirmation?.resourceVersion ?? '—'}</span>
            </Field>
            <Field label="配置源">
              <StatusBadge value={config.persistence.status} />
              <span className="muted"> 游标 {config.persistence.resourceVersion ?? '—'}</span>
            </Field>
          </div>
        ) : null}
        {config?.persistence.lastError ? (
          <p className="gateway-error-text">最近错误：{config.persistence.lastError}</p>
        ) : null}
        <ErrorBanner error={configQuery.error} />
      </section>
    </div>
  );
}
