import { useCallback, useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { isRecord, withNetworkGuard } from '../api/client';
import {
  gatewayConfig,
  gatewayHealth,
  gatewayModels,
  probeGateway,
  updateGatewayConfig,
} from '../api/endpoints';
import { Dialog, ErrorBanner, Field, Icon, Loading, StatusBadge } from '../ui';
import { UpstreamGroupsCard } from './GatewayUpstreamGroups';

// 网关页：#137 只读三卡（health / models / config）+ #144 上游编辑卡
// + #156 预置组自助管理卡（建 / 改名 / 删 / 切，见 GatewayUpstreamGroups.tsx）。
// #144 经维护者拍板解除 #137「网关写零调用」边界——限 PUT /v1/gateway/config
// 与 POST /v1/gateway/probe 两端点（显式反转，见 issue #144）；#154 接入
// POST /v1/gateway/upstreams/{alias}/activate（只传别名，ADR 0010）；metrics 仍不接入。

export default function Gateway() {
  // config 状态提升到页面：生效配置卡与上游编辑卡共用同一份（编辑卡保存后
  // 直接用 PUT 返回的脱敏视图刷新，不重复发 GET）。
  const [config, setConfig] = useState<Schemas['GatewayConfigView'] | null>(null);
  const [configError, setConfigError] = useState<unknown>(null);
  const [configBusy, setConfigBusy] = useState(false);
  const configBusyRef = useRef(false);
  // 模型名单随上游变：以**观察到的 generation 变化**为失效信号（PUT 保存、
  // 生效配置卡刷新带来的外部变更都覆盖），而不是让保存路径去敲计数器。
  const [modelsReloadKey, setModelsReloadKey] = useState(0);
  const seenGenerationRef = useRef<number | null>(null);

  useEffect(() => {
    if (config === null) return;
    if (seenGenerationRef.current === null) {
      seenGenerationRef.current = config.generation; // 首次取到不算变化，避免冷启动多发一次
      return;
    }
    if (seenGenerationRef.current !== config.generation) {
      seenGenerationRef.current = config.generation;
      setModelsReloadKey((k) => k + 1);
    }
  }, [config]);

  const loadConfig = useCallback(async () => {
    if (configBusyRef.current) return;
    configBusyRef.current = true;
    setConfigBusy(true);
    setConfigError(null);
    try {
      setConfig(await withNetworkGuard(() => gatewayConfig()));
    } catch (err) {
      setConfigError(err);
    } finally {
      configBusyRef.current = false;
      setConfigBusy(false);
    }
  }, []);

  useEffect(() => {
    void loadConfig();
  }, [loadConfig]);

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <p className="eyebrow"><Icon name="network" size={13} /> 连接与配置</p>
          <h2>网关</h2>
        </div>
      </div>
      <HealthCard />
      <ConfigCard config={config} error={configError} busy={configBusy} onRefresh={loadConfig} />
      <UpstreamEditCard config={config} onSaved={setConfig} />
      <UpstreamGroupsCard config={config} onConfigChanged={setConfig} onConfigRefresh={() => void loadConfig()} />
      <ModelsCard reloadKey={modelsReloadKey} />
    </div>
  );
}

function HealthCard() {
  const [health, setHealth] = useState<Schemas['GatewayHealthView'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  const load = useCallback(async () => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      setHealth(await withNetworkGuard(() => gatewayHealth()));
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>上游健康</h3>
        </div>
        <button type="button" className="btn btn-small" onClick={() => void load()} disabled={busy}>
          <Icon name="refresh" size={14} className={busy ? 'spin' : undefined} /> {busy ? '检查中…' : '刷新'}
        </button>
      </div>
      {health === null && busy ? <Loading label="正在检查 Gateway…" /> : null}
      {health !== null ? (
        <>
          <div className="row status-line">
            <StatusBadge value={health.status} />
            {health.cached ? <span className="muted">缓存结果</span> : <span className="muted">实时检查</span>}
          </div>
          <div className="field-grid">
            <Field label="检查时间">{health.checkedAt}</Field>
            <Field label="配置 generation">{health.configGeneration}</Field>
            <Field label="详情">{health.detail ?? '—'}</Field>
          </div>
        </>
      ) : null}
      {!busy && health === null && error === null ? <p className="muted">暂无健康数据。</p> : null}
      <ErrorBanner error={error} />
    </section>
  );
}

/** reloadKey 变化（上游切换）时重取——模型名单随上游变，缓存旧列表会误导。 */
function ModelsCard({ reloadKey }: { reloadKey: number }) {
  const [models, setModels] = useState<Schemas['GatewayModelsResponse'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);
  // 请求在飞时到达的重取不丢：标记 pending，本次结束后补一次（否则切换上游后
  // 名单可能停在旧上游状态，正是本卡要消除的误导）。
  const reloadPendingRef = useRef(false);

  const load = useCallback(async () => {
    if (busyRef.current) {
      reloadPendingRef.current = true;
      return;
    }
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      setModels(await withNetworkGuard(() => gatewayModels()));
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
      if (reloadPendingRef.current) {
        reloadPendingRef.current = false;
        void load();
      }
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load, reloadKey]);

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>Gateway 当前可用模型</h3>
        </div>
        <button type="button" className="btn btn-small" onClick={() => void load()} disabled={busy}>
          <Icon name="refresh" size={14} className={busy ? 'spin' : undefined} /> {busy ? '刷新中…' : '刷新'}
        </button>
      </div>
      {models === null && busy ? <Loading label="正在读取模型…" /> : null}
      {models !== null ? <GatewayModelsView models={models} /> : null}
      {!busy && models === null && error === null ? <p className="muted">暂无模型数据。</p> : null}
      <ErrorBanner error={error} />
    </section>
  );
}

/** 上游 /v1/models 原生 JSON 透传（形状未在契约定死）：data[].id 存在则列表化，否则整体 JSON 展示。 */
function GatewayModelsView({ models }: { models: Schemas['GatewayModelsResponse'] }) {
  const data: unknown = models.data;
  if (Array.isArray(data)) {
    const ids = data
      .map((item) => (isRecord(item) && typeof item.id === 'string' ? item.id : null))
      .filter((id): id is string => id !== null);
    const uniqueIds = [...new Set(ids)];
    if (uniqueIds.length > 0) {
      return (
        <ul className="list">
          {uniqueIds.map((id) => (
            <li key={id} className="mono">
              {id}
            </li>
          ))}
        </ul>
      );
    }
  }
  return <pre className="logs">{JSON.stringify(models, null, 2)}</pre>;
}

function ConfigCard({
  config,
  error,
  busy,
  onRefresh,
}: {
  config: Schemas['GatewayConfigView'] | null;
  error: unknown;
  busy: boolean;
  onRefresh: () => void;
}) {
  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>生效配置</h3>
        </div>
        <button type="button" className="btn btn-small" onClick={onRefresh} disabled={busy}>
          <Icon name="refresh" size={14} className={busy ? 'spin' : undefined} /> {busy ? '刷新中…' : '刷新'}
        </button>
      </div>
      {config === null && busy ? <Loading label="正在读取配置…" /> : null}
      {config !== null ? (
        <div className="field-grid">
          <Field label="上游 baseURL"><span className="mono">{config.upstreamBaseURL}</span></Field>
          <Field label="API key">
            {config.apiKey.configured ? `已配置（指纹 ${config.apiKey.fingerprint ?? '—'}）` : '未配置'}
          </Field>
          <Field label="generation">{config.generation}</Field>
          <Field label="加载时间">{config.loadedAt}</Field>
          <Field label="已发布源版本">
            <span className="mono">{config.confirmation?.resourceVersion ?? '—（旧网关未提供确认）'}</span>
            <div className="muted">当前已发布配置快照的源版本；读取结果不是本次保存操作凭证。</div>
          </Field>
          <Field label="配置源健康">
            <StatusBadge value={config.persistence.status} />
            <span className="muted"> 观察游标: {config.persistence.resourceVersion ?? '—'}</span>
            <div className="muted">配置源最近观测的 resourceVersion，不是已发布源版本或保存操作凭证。</div>
            {config.persistence.lastError ? <div className="text-danger">最近错误：{config.persistence.lastError}</div> : null}
          </Field>
        </div>
      ) : null}
      {!busy && config === null && error === null ? <p className="muted">暂无配置数据。</p> : null}
      <ErrorBanner error={error} />
    </section>
  );
}

/**
 * 上游编辑卡（#144 v1）：PUT 全局上游 + 独立探测（POST probe）。
 * 保存与探测是两个显式动作，不做串联：probe 无请求体、只探测**已生效**上游，
 * 存在未保存改动时探测只会验到旧上游（绿灯误导），故 dirty 时禁用探测并说明
 * 原因；保存成功后旧探测结果作废——它描述的是切换前的上游。
 * 保存前必经二次确认（从 → 到 + key 是否更新）：切上游是全局不可逆动作，
 * 误触一次即全线断供（2026-09-17 实测事故 76 秒），无改动时保存直接禁用。
 */
function UpstreamEditCard({
  config,
  onSaved,
}: {
  config: Schemas['GatewayConfigView'] | null;
  onSaved: (next: Schemas['GatewayConfigView']) => void;
}) {
  // baseURL 草稿：null = 未编辑（跟随生效配置），而非一次性回填——否则配置刷新
  // 后输入框会停在旧值、与同卡「当前生效」互相矛盾（切上游是不可逆全局动作，
  // 表单展示值与生效值必须同源）。key 恒不回填、不回显——只写。
  const [baseURLDraft, setBaseURLDraft] = useState<string | null>(null);
  const [apiKey, setApiKey] = useState('');
  const [formError, setFormError] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState<'save' | 'probe' | null>(null);
  const [savedGeneration, setSavedGeneration] = useState<number | null>(null);
  const [probe, setProbe] = useState<ProbeOutcome | null>(null);
  const [pending, setPending] = useState<PendingSwitch | null>(null);
  const busyRef = useRef(false);

  const baseURL = baseURLDraft ?? config?.upstreamBaseURL ?? '';

  // 与生效配置的差异判定用**规范化 origin**：服务端先规范化再比对（显式 :443 /
  // 尾斜杠 / 大小写等价写法视为无变化、不递增 generation），原始串比较会把
  // 等价写法误判成「要切换」，弹出确认框并谎报一次全局切换。
  const baseURLChanged = config !== null && normalizeOrigin(baseURL) !== config.upstreamBaseURL;
  // 表单与生效配置不一致（含填了 key）＝有未保存改动：探测会验到旧上游。
  const dirty = config !== null && (baseURLChanged || apiKey.trim() !== '');
  const probeEnabled = config !== null && !dirty;

  /** 提交入口：先校验，再弹二次确认——确认后才发 PUT。 */
  function onSaveClick() {
    if (busyRef.current) return;
    setFormError(null);
    setError(null);
    const nextBaseURL = baseURL.trim();
    const nextAPIKey = apiKey.trim();
    if (nextBaseURL === '' && nextAPIKey === '') {
      setFormError('至少填写一项：上游 baseURL 或 API key（留空的字段表示不修改）。');
      return;
    }
    if (nextBaseURL !== '') {
      const invalid = validateUpstreamBaseURL(nextBaseURL);
      if (invalid !== null) {
        setFormError(invalid);
        return;
      }
    }
    // 空串 = 本次不修改（与契约的「缺省/null = 不修改」同义）；显式空串会被服务端拒绝。
    setPending({
      upstreamBaseURL: nextBaseURL === '' ? null : nextBaseURL,
      apiKey: nextAPIKey === '' ? null : nextAPIKey,
    });
  }

  async function onConfirmSwitch() {
    if (busyRef.current || pending === null) return;
    const req: Schemas['GatewayConfigUpdate'] = {};
    if (pending.upstreamBaseURL !== null) req.upstreamBaseURL = pending.upstreamBaseURL;
    if (pending.apiKey !== null) req.apiKey = pending.apiKey;

    busyRef.current = true;
    setBusy('save');
    setError(null);
    try {
      const next = await withNetworkGuard(() => updateGatewayConfig(req));
      onSaved(next);
      setBaseURLDraft(null);
      setApiKey('');
      setSavedGeneration(next.generation);
      setProbe(null); // 旧探测结果描述的是切换前的上游，已失效
      setPending(null);
    } catch (err) {
      setError(err); // 失败留在卡内展示，确认面板保持打开以便重试或取消
    } finally {
      busyRef.current = false;
      setBusy(null);
    }
  }

  async function onProbe() {
    if (busyRef.current || config === null || dirty) return;
    busyRef.current = true;
    setBusy('probe');
    setError(null);
    // 记录探测对象：probe 无请求体，验的只能是当时已生效的那个上游。
    const targetBaseURL = config.upstreamBaseURL;
    try {
      const health = await withNetworkGuard(() => probeGateway());
      setProbe({ kind: 'ok', health, targetBaseURL });
    } catch (err) {
      setProbe({ kind: 'error', error: err, targetBaseURL });
    } finally {
      busyRef.current = false;
      setBusy(null);
    }
  }

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>切换上游</h3>
        </div>
      </div>
      <div className="banner banner-warn" role="note">
        全局动作——修改共享上游配置；成功只确认处理请求的网关实例已生效；不自动回滚，如需回退请改回原值重新提交。
      </div>
      <div className="stack">
        <label className="field-label">
          上游 baseURL
          <input
            className="mono"
            value={baseURL}
            onChange={(e) => {
              setBaseURLDraft(e.target.value);
              setFormError(null);
            }}
            placeholder="https://api.example.com（仅 origin，不含路径 / 查询）"
            autoComplete="off"
            spellCheck={false}
          />
        </label>
        <label className="field-label">
          API key（留空 = 不修改）
          <input
            type="password"
            value={apiKey}
            onChange={(e) => {
              setApiKey(e.target.value);
              setFormError(null);
            }}
            placeholder="只写不回显；提交后仅显示脱敏指纹"
            autoComplete="new-password"
          />
        </label>
        {config !== null ? (
          <p className="muted">
            当前生效：<span className="mono">{config.upstreamBaseURL}</span>
            {config.apiKey.configured
              ? ` · key 已配置（指纹 ${config.apiKey.fingerprint ?? '—'}）`
              : ' · key 未配置'}
          </p>
        ) : null}
        {formError !== null ? (
          <div className="banner banner-error" role="alert">
            {formError}
          </div>
        ) : null}
        <ErrorBanner error={error} />
        <div className="row form-actions">
          <button type="button" className="btn btn-primary" onClick={onSaveClick} disabled={busy !== null || !dirty}>
            <Icon name={busy === 'save' ? 'refresh' : 'check'} size={14} className={busy === 'save' ? 'spin' : undefined} />{' '}
            {busy === 'save' ? '保存中…' : '保存'}
          </button>
          <button type="button" className="btn" onClick={() => void onProbe()} disabled={busy !== null || !probeEnabled}>
            <Icon name={busy === 'probe' ? 'refresh' : 'power'} size={14} className={busy === 'probe' ? 'spin' : undefined} />{' '}
            {busy === 'probe' ? '探测中…' : '探测'}
          </button>
        </div>
        <p className="muted">
          探测无请求体，只验当前已生效上游
          {config !== null ? <span className="mono">{` ${config.upstreamBaseURL}`}</span> : null}
          {dirty
            ? '——有未保存的改动，先保存再探测（保存与探测互相独立，探测失败不回滚）。'
            : '；无改动时保存不可用。'}
        </p>
        {savedGeneration !== null ? (
          <div className="banner banner-info" role="status">
            <div className="banner-title banner-title-icon"><Icon name="check" size={15} /> 已确认保存全局上游（generation {savedGeneration}）</div>
            <div>本次配置已确认写入 Secret，并在处理本次请求的网关实例完成生效；已注入容器的 catalog 快照不受影响。</div>
            <div className="banner-meta">可用性需另点「探测」验证；不自动回滚，如需回退把上游改回原值重新提交。</div>
          </div>
        ) : null}
        {probe !== null ? <ProbeOutcomeView outcome={probe} /> : null}
      </div>
      {pending !== null ? (
        <ConfirmSwitchDialog
          pending={pending}
          current={config}
          busy={busy === 'save'}
          error={error}
          onCancel={() => setPending(null)}
          onConfirm={() => void onConfirmSwitch()}
        />
      ) : null}
    </section>
  );
}

type PendingSwitch = {
  /** 目标 baseURL；null = 本次不改 baseURL（与契约「缺省/null = 不修改」同义）。 */
  upstreamBaseURL: string | null;
  /** 目标 API key；null = 本次不改 key。值只用于判断是否更新，不回显。 */
  apiKey: string | null;
};

/** 切换前二次确认：把「从 → 到」摊开（含 key 是否更新），确认后才发 PUT。 */
function ConfirmSwitchDialog({
  pending,
  current,
  busy,
  error,
  onCancel,
  onConfirm,
}: {
  pending: PendingSwitch;
  current: Schemas['GatewayConfigView'] | null;
  busy: boolean;
  error: unknown;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  // 与 dirty 同口径：规范化后比较，等价写法不谎报成一次切换。
  const baseURLChanged =
    pending.upstreamBaseURL !== null &&
    (current === null || normalizeOrigin(pending.upstreamBaseURL) !== current.upstreamBaseURL);
  return (
    <Dialog title="确认切换 responses 上游？" onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <div className="field-grid">
          <Field label="当前生效">
            <span className="mono">{current !== null ? current.upstreamBaseURL : '读取中…'}</span>
          </Field>
          <Field label="切换为">
            {baseURLChanged ? (
              <span className="mono">{pending.upstreamBaseURL}</span>
            ) : (
              <span className="muted">baseURL 不变</span>
            )}
          </Field>
          <Field label="API key">{pending.apiKey !== null ? '将更新为新值（只写不回显）' : '不变'}</Field>
          <Field label="生效方式">确认 Secret 写入后在处理请求的实例生效</Field>
        </div>
        <div className="banner banner-warn" role="note">
          responses 槽会同时影响 Codex worker；共享配置修改，仅确认处理请求的网关实例生效；<strong>不自动回滚</strong>，如需回退只能改回原值再切一次。
        </div>
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-primary" onClick={onConfirm} disabled={busy}>
            <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} />{' '}
            {busy ? '切换中…' : '确认切换'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}

type ProbeOutcome =
  | { kind: 'ok'; health: Schemas['GatewayHealthView']; targetBaseURL: string }
  | { kind: 'error'; error: unknown; targetBaseURL: string };

/** 探测结果（独立动作）：明示探测对象，避免误读为验证了表单里的未保存值。 */
function ProbeOutcomeView({ outcome }: { outcome: ProbeOutcome }) {
  if (outcome.kind === 'error') {
    return (
      <div className="banner banner-error" role="alert">
        <div className="banner-title banner-title-icon"><Icon name="alert" size={15} /> 探测未完成（调用失败）</div>
        <div>{outcome.error instanceof Error ? outcome.error.message : String(outcome.error)}</div>
        <div className="banner-meta">探测对象：<span className="mono">{outcome.targetBaseURL}</span>（已生效上游，未因失败回滚）。</div>
      </div>
    );
  }
  const { health, targetBaseURL } = outcome;
  const ok = health.status === 'ok';
  return (
    <div className={ok ? 'banner banner-info' : 'banner banner-error'} role={ok ? 'status' : 'alert'}>
      <div className="banner-title banner-title-icon">
        <Icon name={ok ? 'check' : 'alert'} size={15} /> {ok ? '探测通过：上游可用' : '探测失败：上游异常'}
      </div>
      {/* 成功态也要带 detail：网关在「/v1/models 非 2xx（401/403/404）」时判 ok 并写明
          这是链路可达而非能力证明——隐藏它会让绿灯读起来比网关实际断言更强。 */}
      {health.detail !== undefined ? (
        <div>{health.detail}</div>
      ) : ok ? null : (
        <div>上游不可用。</div>
      )}
      <div className="banner-meta">
        探测对象：<span className="mono">{targetBaseURL}</span> · {health.checkedAt} · generation {health.configGeneration} · {health.cached ? '缓存结果' : '实时探测'}
      </div>
    </div>
  );
}

/** 客户端预校验，对齐服务端 origin-only 规则（ADR 0003：禁 path/query/fragment/userinfo）。 */
function validateUpstreamBaseURL(value: string): string | null {
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    return '上游 baseURL 必须是合法的 http(s) 地址。';
  }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') return '上游 baseURL 仅支持 http(s)。';
  if (url.username !== '' || url.password !== '') return '上游 baseURL 不允许携带用户名 / 密码。';
  if ((url.pathname !== '' && url.pathname !== '/') || url.search !== '' || url.hash !== '') {
    return '上游 baseURL 只允许 origin（不含路径 / 查询 / 片段）。';
  }
  return null;
}

/** 规范化 origin；不可解析/非 origin-only（带路径、查询、片段、用户信息）时原样返回。
 *  用于与服务端「先规范化再比对」对齐的差异判定：合法等价写法（尾斜杠、显式 :443、
 *  主机大小写）视为无变化；非法输入保留原串 → 判为改动，保存时给出明确校验错误。 */
function normalizeOrigin(value: string): string {
  const trimmed = value.trim();
  let url: URL;
  try {
    url = new URL(trimmed);
  } catch {
    return trimmed;
  }
  if (
    (url.pathname !== '' && url.pathname !== '/') ||
    url.search !== '' ||
    url.hash !== '' ||
    url.username !== '' ||
    url.password !== ''
  ) {
    return trimmed;
  }
  return url.origin;
}
