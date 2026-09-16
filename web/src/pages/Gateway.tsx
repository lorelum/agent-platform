import { useState } from 'react';
import type { Schemas } from '../api/client';
import { isRecord, withNetworkGuard } from '../api/client';
import { gatewayConfig, gatewayHealth, gatewayModels } from '../api/endpoints';
import { ErrorBanner, Field, StatusBadge } from '../ui';

// 网关页（只读，#137）：health / models / config 三个 GET。
// 写操作（PUT /gateway/config、probe、metrics）不进前端——密钥纪律 + 全局爆炸半径。

export default function Gateway() {
  return (
    <div className="page">
      <h2>网关（只读）</h2>
      <p className="muted">
        排障入口：health 看上游状态、models 看 Gateway 当前可用模型、config 看生效配置（key 仅指纹脱敏展示）。
      </p>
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

  // 展示纪律：503 仍解析并完整展示 GatewayHealthView（脱敏上游不可用详情），
  // status=upstream-error 徽章 + detail 可见——异常态非静默（endpoints 层已吞 503 状态码语义）。
  async function load() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const h = await withNetworkGuard(() => gatewayHealth());
      setHealth(h);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <h3>上游健康</h3>
      {health === null ? (
        <div className="row">
          <button type="button" className="btn" onClick={() => void load()} disabled={busy}>
            {busy ? '检查中…' : '检查健康'}
          </button>
        </div>
      ) : (
        <>
          <div className="row">
            <StatusBadge value={health.status} />
            {health.cached ? <span className="muted">（缓存结果）</span> : null}
            <button type="button" className="btn btn-small" onClick={() => void load()} disabled={busy}>
              {busy ? '刷新中…' : '刷新'}
            </button>
          </div>
          <div className="field-grid">
            <Field label="检查时间">{health.checkedAt}</Field>
            <Field label="配置 generation">{health.configGeneration}</Field>
            <Field label="详情">{health.detail ?? '—'}</Field>
          </div>
        </>
      )}
      <ErrorBanner error={error} />
    </section>
  );
}

function ModelsCard() {
  const [models, setModels] = useState<Schemas['GatewayModelsResponse'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  async function load() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const m = await withNetworkGuard(() => gatewayModels());
      setModels(m);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <h3>Gateway 当前可用模型</h3>
      <p className="muted">经 Gateway 数据面 GET /v1/models 透传（与 Catalog 页的「当前上游模型名单」是两个不同名单）。</p>
      {models === null ? (
        <div className="row">
          <button type="button" className="btn" onClick={() => void load()} disabled={busy}>
            {busy ? '拉取中…' : '拉取模型'}
          </button>
        </div>
      ) : (
        <>
          <div className="row">
            <button type="button" className="btn btn-small" onClick={() => void load()} disabled={busy}>
              {busy ? '刷新中…' : '刷新'}
            </button>
          </div>
          <GatewayModelsView models={models} />
        </>
      )}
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
    if (ids.length > 0) {
      return (
        <ul className="list">
          {ids.map((id) => (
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

  async function load() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const c = await withNetworkGuard(() => gatewayConfig());
      setConfig(c);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <h3>生效配置</h3>
      {config === null ? (
        <div className="row">
          <button type="button" className="btn" onClick={() => void load()} disabled={busy}>
            {busy ? '加载中…' : '读取配置'}
          </button>
        </div>
      ) : (
        <>
          <div className="row">
            <button type="button" className="btn btn-small" onClick={() => void load()} disabled={busy}>
              {busy ? '刷新中…' : '刷新'}
            </button>
          </div>
          <div className="field-grid">
            <Field label="上游 baseURL">{config.upstreamBaseURL}</Field>
            <Field label="API key">
              {config.apiKey.configured ? `已配置（指纹 ${config.apiKey.fingerprint ?? '—'}）` : '未配置'}
            </Field>
            <Field label="generation">{config.generation}</Field>
            <Field label="加载时间">{config.loadedAt}</Field>
            <Field label="Secret 持久化">
              <StatusBadge value={config.persistence.status} />（resourceVersion:{' '}
              {config.persistence.resourceVersion ?? '—'}
              {config.persistence.lastError ? `，最近错误：${config.persistence.lastError}` : ''}）
            </Field>
          </div>
        </>
      )}
      <ErrorBanner error={error} />
    </section>
  );
}
