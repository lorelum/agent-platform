import { useCallback, useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { isRecord, withNetworkGuard } from '../api/client';
import { gatewayConfig, gatewayHealth, gatewayModels } from '../api/endpoints';
import { ErrorBanner, Field, Icon, Loading, StatusBadge } from '../ui';

// 网关页（只读，#137）：health / models / config 三个 GET。
// 写操作（PUT /gateway/config、probe、metrics）不进前端——密钥纪律 + 全局爆炸半径。

export default function Gateway() {
  return (
    <div className="page">
      <div className="page-head">
        <div>
          <p className="eyebrow"><Icon name="network" size={13} /> 连接与配置</p>
          <h2>网关</h2>
          <p className="muted">查看上游状态、可用模型和生效配置。</p>
        </div>
        <span className="readonly-pill"><Icon name="check" size={13} /> 只读</span>
      </div>
      <HealthCard />
      <ModelsCard />
      <ConfigCard />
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
          <span className="muted">异常时 Gateway 仍可能返回 503 + 健康视图。</span>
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

function ModelsCard() {
  const [models, setModels] = useState<Schemas['GatewayModelsResponse'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  const load = useCallback(async () => {
    if (busyRef.current) return;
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
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>Gateway 当前可用模型</h3>
          <span className="muted">来自 Gateway 数据面 /v1/models。</span>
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

function ConfigCard() {
  const [config, setConfig] = useState<Schemas['GatewayConfigView'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  const load = useCallback(async () => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      setConfig(await withNetworkGuard(() => gatewayConfig()));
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
          <h3>生效配置</h3>
          <span className="muted">API key 只显示是否配置和脱敏指纹。</span>
        </div>
        <button type="button" className="btn btn-small" onClick={() => void load()} disabled={busy}>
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
          <Field label="Secret 持久化">
            <StatusBadge value={config.persistence.status} />
            <span className="muted"> resourceVersion: {config.persistence.resourceVersion ?? '—'}</span>
            {config.persistence.lastError ? <div className="text-danger">最近错误：{config.persistence.lastError}</div> : null}
          </Field>
        </div>
      ) : null}
      {!busy && config === null && error === null ? <p className="muted">暂无配置数据。</p> : null}
      <ErrorBanner error={error} />
    </section>
  );
}
