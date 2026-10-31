import type { GatewayProtocol, Schemas } from '../../api/client';
import { ApiError, authedFetch, isRecord, parseErrorResponse, readJson } from '../../api/client';

/**
 * 模型名单（控制面代理，id 最小投影）。protocol 缺省 = responses；alias 缺省或空 = 该协议默认槽，
 * 指定 = 该预置上游组（#146）。两者均与激活状态无关，只读、不激活。
 * 400=protocol 非法 / 503=协议槽未配置 / 404=别名未定义 / 502=被拒或端点不支持 / 504=超时。
 */
export async function listUpstreamModels(
  alias?: string,
  protocol?: GatewayProtocol,
): Promise<Schemas['UpstreamModelList']> {
  const params = new URLSearchParams();
  if (alias !== undefined && alias !== '') params.set('alias', alias);
  if (protocol !== undefined) params.set('protocol', protocol);
  const query = params.toString() === '' ? '' : `?${params.toString()}`;
  const res = await authedFetch(`/v1/catalog/upstream-models${query}`);
  return readJson(res);
}

// ---- gateway（GET 只读 + #144 上游写两端点）----

export async function updateGatewayConfig(
  req: Schemas['GatewayConfigUpdate'],
): Promise<Schemas['GatewayConfigView']> {
  const res = await configWriteFetch('/v1/gateway/config', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return confirmedConfig(res);
}

export async function updateGatewayProtocolConfig(
  protocol: GatewayProtocol,
  req: Schemas['GatewayConfigUpdate'],
): Promise<Schemas['GatewayConfigView']> {
  return confirmedConfig(
    await configWriteFetch(`/v1/gateway/protocols/${protocol}/config`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(req),
    }),
  );
}

export async function gatewayConfig(): Promise<Schemas['GatewayConfigView']> {
  const res = await authedFetch('/v1/gateway/config');
  return readJson(res);
}

/**
 * 预置上游组与当前生效组（#146 / #156）：每组给别名 + baseURL + key 指纹
 * （中转站场景 baseURL 恒定、套餐差别只在 key，指纹是界面上区分与对账的依据）；
 * 凭据明文不出接口。
 */
export async function gatewayUpstreams(): Promise<Schemas['GatewayUpstreamsView']> {
  const res = await authedFetch('/v1/gateway/upstreams');
  return readJson(res);
}

/** Create a preset without replacing an existing alias. */
export async function createGatewayUpstreamGroup(
  alias: string,
  req: Schemas['GatewayUpstreamGroupCreate'],
): Promise<Schemas['GatewayUpstreamGroup']> {
  const res = await authedFetch(`/v1/gateway/upstreams/${encodeURIComponent(alias)}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

/** Omitted fields stay inside the gateway; credentials are never read back. */
export async function updateGatewayUpstreamGroup(
  alias: string,
  req: Schemas['GatewayUpstreamGroupUpdate'],
): Promise<Schemas['GatewayUpstreamGroup']> {
  const res = await authedFetch(`/v1/gateway/upstreams/${encodeURIComponent(alias)}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

/** 协议生效槽（ADR 0021）：未配置的槽 upstreamBaseURL="" 且 apiKey.configured=false。 */
export async function gatewayProtocolConfig(
  protocol: GatewayProtocol,
): Promise<Schemas['GatewayConfigView']> {
  const res = await authedFetch(`/v1/gateway/protocols/${protocol}/config`);
  return readJson(res);
}

/** 预置组列表 + 该协议槽的生效组（ADR 0021）；responses 与 gatewayUpstreams() 相同。 */
export async function gatewayProtocolUpstreams(
  protocol: GatewayProtocol,
): Promise<Schemas['GatewayUpstreamsView']> {
  const res = await authedFetch(`/v1/gateway/protocols/${protocol}/upstreams`);
  return readJson(res);
}

/** 把预置组设为某协议的默认项（预置组是全局别名；responses 槽同时服务 Codex worker）。 */
export async function activateGatewayProtocolUpstream(
  protocol: GatewayProtocol,
  alias: string,
): Promise<Schemas['GatewayConfigView']> {
  const res = await configWriteFetch(
    `/v1/gateway/protocols/${protocol}/upstreams/${encodeURIComponent(alias)}/activate`,
    { method: 'POST' },
  );
  return confirmedConfig(res);
}

/**
 * 删除一个预置上游组（#156）：仍有 profile 引用该别名 → 409（先重绑再删）；
 * 否则转发网关删除（existed=false 表示该组此前不存在，幂等）。
 */
export async function deleteGatewayUpstreamGroup(
  alias: string,
): Promise<Schemas['GatewayUpstreamAliasResult']> {
  const res = await authedFetch(`/v1/gateway/upstreams/${encodeURIComponent(alias)}`, { method: 'DELETE' });
  return readJson(res);
}

/**
 * 改预置上游组别名（#156）：网关先原子改键名（不改值、不碰生效槽），CP 随后把引用
 * 旧名的 profile 重绑到新名——失败项在 failed 里逐条返回，不回滚（键名已改）。
 */
export async function renameGatewayUpstream(
  alias: string,
  req: Schemas['GatewayUpstreamGroupRename'],
): Promise<Schemas['GatewayUpstreamRenameResult']> {
  const res = await authedFetch(`/v1/gateway/upstreams/${encodeURIComponent(alias)}/rename`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}


function isConfirmedConfig(view: unknown): view is Schemas['GatewayConfigView'] {
  if (
    !isRecord(view) ||
    !isRecord(view.confirmation) ||
    !isRecord(view.apiKey) ||
    !isRecord(view.persistence)
  )
    return false;
  const confirmation = view.confirmation;
  const apiKey = view.apiKey;
  const persistence = view.persistence;
  if (
    confirmation.semantics !== 'persist-first' ||
    typeof confirmation.resourceVersion !== 'string' ||
    !confirmation.resourceVersion.trim() ||
    typeof view.generation !== 'number' ||
    !Number.isSafeInteger(view.generation) ||
    view.generation <= 0 ||
    typeof view.loadedAt !== 'string' ||
    !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(view.loadedAt) ||
    !Number.isFinite(Date.parse(view.loadedAt)) ||
    Date.parse(view.loadedAt) === Date.parse('0001-01-01T00:00:00Z') ||
    typeof view.upstreamBaseURL !== 'string' ||
    !/^https?:\/\/[^/?#]+\/?$/.test(view.upstreamBaseURL) ||
    apiKey.configured !== true ||
    typeof apiKey.fingerprint !== 'string' ||
    !apiKey.fingerprint.trim() ||
    persistence.status !== 'synced' ||
    persistence.resourceVersion !== confirmation.resourceVersion ||
    (persistence.lastError !== null && typeof persistence.lastError !== 'string')
  )
    return false;
  try {
    const origin = new URL(view.upstreamBaseURL);
    return (
      !!origin.hostname &&
      !origin.username &&
      !origin.password &&
      !view.upstreamBaseURL.includes('@') &&
      (origin.pathname === '' || origin.pathname === '/') &&
      !origin.search &&
      !origin.hash
    );
  } catch {
    return false;
  }
}

async function confirmedConfig(res: Response): Promise<Schemas['GatewayConfigView']> {
  if (!res.ok) throw await parseErrorResponse(res);
  let view: unknown;
  try {
    view = await res.json();
  } catch {
    throw unknownConfigWrite();
  }
  if (res.status !== 200 || !isConfirmedConfig(view)) throw unknownConfigWrite();
  return view;
}

function unknownConfigWrite(): ApiError {
  return new ApiError(
    504,
    'GATEWAY_CONFIG_WRITE_UNKNOWN',
    '保存结果未知：实际配置可能已变更。草稿已保留，请刷新核验，不要自动重试。',
    null,
  );
}

async function configWriteFetch(path: string, init: RequestInit): Promise<Response> {
  try {
    return await authedFetch(path, init);
  } catch (err) {
    // Preserve controlled CP responses; only transport failures become unknown.
    if (err instanceof ApiError) throw err;
    throw unknownConfigWrite();
  }
}
