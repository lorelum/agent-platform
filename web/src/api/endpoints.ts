// 端点封装：#137 消费面（auth / containers / catalog / gateway 只读）+
// #144 上游写切片（PUT /v1/gateway/config、POST /v1/gateway/probe——维护者
// 显式反转 #137「网关写零调用」边界，限这两个端点，见 issue #144）+
// #154 容器运维闭环（POST /v1/containers 创建、期望配置 GET/PUT、
// 预置组 activate）——全部消费既有端点，零契约变更。
// 反向边界：不封装任何会话端点（会话交互走 paseo 通道直连 worker；
// 原 planned 的 stream/message/approval 三端点已随 #183 从契约删除，
// 未来需要时按契约流程重新立项）。
import type { GatewayProtocol, Schemas } from './client';
import {
  ApiError,
  authedFetch,
  errorFromBody,
  expectNoContent,
  isRecord,
  parseErrorResponse,
  readJson,
  readText,
} from './client';
import type { operations } from './types';

// ---- auth ----

/** 校验管理员 token。成功 204 无 body（不得调 json()）；失败 401/400。 */
export async function login(token: string): Promise<void> {
  const res = await fetch('/v1/auth/login', {
    cache: 'no-store',
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token } satisfies Schemas['LoginRequest']),
  });
  if (res.status === 204) return;
  throw await parseErrorResponse(res);
}

// ---- containers ----

export async function listContainers(
  filters: {
    pageToken?: string;
    pageSize?: number;
    q?: string;
    status?: string;
    agent?: string;
  } = {},
): Promise<Schemas['ContainerList']> {
  const query = new URLSearchParams();
  if (filters.pageToken) query.set('page_token', filters.pageToken);
  if (filters.pageSize !== undefined) query.set('page_size', String(filters.pageSize));
  if (filters.q?.trim()) query.set('q', filters.q.trim());
  if (filters.status) query.set('status', filters.status);
  if (filters.agent) query.set('agent', filters.agent);
  const res = await authedFetch(`/v1/containers${query.size > 0 ? `?${query}` : ''}`);
  return readJson(res);
}

/** 读取全部容器页。调用方只需要展示选择器时使用，避免静默漏掉后续页。 */
export async function listAllContainers(): Promise<Schemas['ContainerSummary'][]> {
  const items: Schemas['ContainerSummary'][] = [];
  let pageToken: string | undefined;
  do {
    const page = await listContainers({ pageToken });
    items.push(...page.items);
    pageToken = page.next_page_token || undefined;
  } while (pageToken !== undefined);
  return items;
}

export async function getContainer(id: string): Promise<Schemas['ContainerDetail']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}`);
  return readJson(res);
}

export async function getResidentCandidate(): Promise<Schemas['ResidentCombination']> {
  return readJson(await authedFetch('/v1/resident-candidate'));
}

export async function registerResidentCandidate(
  candidate: Schemas['ResidentCombination'],
): Promise<Schemas['ResidentCombination']> {
  return readJson(
    await authedFetch('/v1/resident-candidate', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(candidate),
    }),
  );
}

export async function updateResidentCombination(
  id: string,
  request: operations['updateResidentCombination']['requestBody']['content']['application/json'],
  key: string,
): Promise<Schemas['ContainerDetail']> {
  return readJson(
    await authedFetch(`/v1/containers/${encodeURIComponent(id)}/runtime-update`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'Idempotency-Key': key },
      body: JSON.stringify(request),
    }),
  );
}

export async function collectResidentFacts(id: string): Promise<Schemas['ResidentResources']> {
  return readJson(
    await authedFetch(`/v1/containers/${encodeURIComponent(id)}/facts`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: '{}',
    }),
  );
}

/**
 * 创建容器（#154）：202 受理制，`Idempotency-Key` **required**。
 * 重放语义（后端实现边界）：同 key 同 body → 与新建**同样报文**（202 + Location，
 * 不返回 replay 标志）→ 调用方只能提示「已受理」；同 key 不同 body → 409。
 * 因此 key 的生命周期 = 一次表单实例（重试复用，新表单重新生成）。
 */
export async function createContainer(
  req: Schemas['CreateContainerRequest'],
  idempotencyKey: string,
): Promise<Schemas['ContainerOperationResponse']> {
  const res = await authedFetch('/v1/containers', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'Idempotency-Key': idempotencyKey },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

/** 容器期望配置 + revision（未设置过时 config=null；version 恒返回）。 */
export async function getContainerConfig(id: string): Promise<Schemas['ContainerConfig']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}/config`);
  return readJson(res);
}

/**
 * 以版本号更新期望配置（乐观并发）。409 = version 过期（他处已更新）→ 调用方须
 * 重新拉取 version/config 后重试。注意：只写期望态，**不触发生效**（codex 的
 * config/catalog 是 startup-only，需下次激活链才进容器——激活以 pod 内进程
 * 重启生效、pod 不重建，#174）。
 */
export async function updateContainerConfig(
  id: string,
  req: Schemas['ConfigUpdateRequest'],
): Promise<Schemas['ConfigUpdateResponse']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}/config`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

/** 唤醒只受理准备请求；202 creating / 200 running，不创建原生会话。 */
export async function wakeContainer(id: string): Promise<Schemas['ContainerOperationResponse']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}/wake`, { method: 'POST' });
  return readJson(res);
}

/**
 * 重启 running 容器（滚动重建，状态不变）。202 受理制；非 running 409——
 * released 容器的恢复入口是显式 wake，不走 restart。
 */
export async function restartContainer(id: string): Promise<Schemas['ContainerOperationResponse']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}`, { method: 'POST' });
  return readJson(res);
}

/** 释放容器（Scale 0）。202 受理制：返回只代表"已受理"，released 状态刷新后可见。 */
export async function releaseContainer(id: string): Promise<Schemas['ContainerOperationResponse']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}/release`, { method: 'POST' });
  return readJson(res);
}

/**
 * 真删除（PVC×3 与 Secret，不可逆）。二段确认：query confirm 必须等于
 * containerId；缺失时后端 400 CONFIRM_REQUIRED 并指引先 /release。
 */
export async function purgeContainer(id: string): Promise<Schemas['ContainerOperationResponse']> {
  const query = new URLSearchParams({ confirm: id });
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}?${query}`, {
    method: 'DELETE',
  });
  // purge 与 profile delete 不同：契约返回 202 + ContainerOperationResponse，
  // 不能复用只接受 204 的 expectNoContent。
  return readJson(res);
}

/** 容器日志（text/plain）。本期仅 tail 拉取 + 手动刷新，无 follow。 */
export async function getContainerLogs(id: string, tail: number): Promise<string> {
  const query = new URLSearchParams({ tail: String(tail) });
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}/logs?${query}`);
  return readText(res);
}

// ---- catalog ----

export async function listProfiles(): Promise<Schemas['CatalogProfileList']> {
  const res = await authedFetch('/v1/catalog/profiles');
  return readJson(res);
}

export async function getProfile(id: string): Promise<Schemas['CatalogProfile']> {
  const res = await authedFetch(`/v1/catalog/profiles/${encodeURIComponent(id)}`);
  return readJson(res);
}

export async function createProfile(
  req: Schemas['CatalogProfileCreateRequest'],
): Promise<Schemas['CatalogProfile']> {
  const res = await authedFetch('/v1/catalog/profiles', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

/** 编辑：组装 CatalogProfileUpdateRequest（无 id 字段；id 只读不可改）。 */
export async function updateProfile(
  id: string,
  req: Schemas['CatalogProfileUpdateRequest'],
): Promise<Schemas['CatalogProfile']> {
  const res = await authedFetch(`/v1/catalog/profiles/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

/** 删除。204 成功；被容器引用时 409（契约：引用时拒绝删除）。 */
export async function deleteProfile(id: string): Promise<void> {
  const res = await authedFetch(`/v1/catalog/profiles/${encodeURIComponent(id)}`, {
    method: 'DELETE',
  });
  await expectNoContent(res);
}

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

/**
 * 按容器激活 profile。202 受理制：受理校验通过即返回，链体（DB 期望态 →
 * ConfigMap patch → 文件、目录确认及定向原生 reload；失败保留 Pod）后台执行；
 * 生效结果经 getCatalogActivationStatus 轮询回读（#174 新增，取代旧「无
 * 已生效回读源」契约边界 #137）。
 */
export async function activateProfile(
  containerId: string,
  profileId: string,
): Promise<Schemas['ActivateCatalogProfileResponse']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(containerId)}/catalog-profile`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ profileId } satisfies Schemas['ActivateCatalogProfileRequest']),
  });
  return readJson(res);
}

/**
 * 激活状态与逐项证据回读：none / activating / activated / partial / failed / unknown。
 * 受理后轮询至终态；at 为 UTC 秒级，单次读取失败不应终止轮询（超时兜底）。
 */
export async function getCatalogActivationStatus(
  containerId: string,
  operationId?: string,
): Promise<Schemas['CatalogActivationStatus']> {
  const query = operationId ? `?operationId=${encodeURIComponent(operationId)}` : '';
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(containerId)}/catalog-profile${query}`);
  return readJson(res);
}

// ---- gateway（GET 只读 + #144 上游写两端点）----

/**
 * Responses 默认槽健康。解析纪律与 probe 共用（见 parseGatewayHealthOrThrow）：
 * 503 仍按 GatewayHealthView 脱敏详情返回，不泛化为错误。
 */
export async function gatewayHealth(): Promise<Schemas['GatewayHealthView']> {
  return parseGatewayHealthOrThrow(await authedFetch('/v1/gateway/health'));
}

/**
 * 强制探测**已生效的 Responses 默认槽**（POST 无请求体；服务端不收候选值）。因此只适用于
 * 写入后验证新上游；作为表单的前置校验只会验到旧上游（#144）。
 */
export async function probeGateway(): Promise<Schemas['GatewayHealthView']> {
  return parseGatewayHealthOrThrow(await authedFetch('/v1/gateway/probe', { method: 'POST' }));
}

/**
 * 更新全局上游配置（#144）。缺省字段 = 不修改；显式空字符串会被后端 400 拒绝，
 * 因此调用方只传非空字段；apiKey 只写不回显（响应只含 configured + 脱敏指纹）。
 */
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

/**
 * health / probe 共用解析纪律：200 与 503 都可能是 GatewayHealthView
 * （503 = 脱敏的上游不可用详情）；body 有两种形态（冒烟实测）：网关侧返回的
 * GatewayHealthView，以及 CP 侧网关集成未配置时的 ErrorResponse envelope——
 * 按字段形状窄化区分，后者抛 ApiError（复用已读 body，不二次读取）；
 * 其余状态码（502/504 等）走 ErrorResponse。
 */
async function parseGatewayHealthOrThrow(res: Response): Promise<Schemas['GatewayHealthView']> {
  if (res.ok || res.status === 503) {
    let body: unknown = null;
    try {
      body = await res.json();
    } catch {
      // body 非 JSON：走下方错误路径
    }
    if (isGatewayHealthView(body)) return body;
    throw errorFromBody(res, body);
  }
  throw await parseErrorResponse(res);
}

function isGatewayHealthView(v: unknown): v is Schemas['GatewayHealthView'] {
  return (
    isRecord(v) &&
    (v.status === 'ok' || v.status === 'upstream-error') &&
    typeof v.checkedAt === 'string' &&
    typeof v.cached === 'boolean' &&
    typeof v.configGeneration === 'number'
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

// ---- OMP 配置（#321）----
//
// 契约：列表/读取默认脱敏，credentials=include 才返回 Secret 真值；响应全部
// no-store（authedFetch 已固定）。前端不写 localStorage、不记录原值。

export type OmpConfigProfile = Schemas['OMPConfig'];
export type OmpApplyStatus = Schemas['OMPApplyStatus'];

export async function listOmpConfigs(): Promise<Schemas['OMPConfigList']> {
  return readJson(await authedFetch('/v1/omp-configs'));
}

/** credentials=true 仅在管理员显式查看/编辑时使用；返回真实 YAML 凭据。 */
export async function getOmpConfig(id: string, credentials = false): Promise<OmpConfigProfile> {
  const query = credentials ? '?credentials=include' : '';
  return readJson(await authedFetch(`/v1/omp-configs/${encodeURIComponent(id)}${query}`));
}

export async function createOmpConfig(req: Schemas['OMPConfigCreateRequest']): Promise<OmpConfigProfile> {
  const res = await authedFetch('/v1/omp-configs', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

export async function updateOmpConfig(
  id: string,
  req: Schemas['OMPConfigUpdateRequest'],
): Promise<OmpConfigProfile> {
  const res = await authedFetch(`/v1/omp-configs/${encodeURIComponent(id)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return readJson(res);
}

/** 204；仍被容器（含 released）应用时 409 CONFIG_IN_USE。 */
export async function deleteOmpConfig(id: string): Promise<void> {
  return expectNoContent(
    await authedFetch(`/v1/omp-configs/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  );
}

/** 导出为 JSON 附件；默认脱敏，include=true 是显式含真实凭据导出。 */
export async function exportOmpConfig(
  id: string,
  includeCredentials: boolean,
): Promise<{ filename: string; blob: Blob }> {
  const query = includeCredentials ? '?credentials=include' : '';
  const res = await authedFetch(`/v1/omp-configs/${encodeURIComponent(id)}/export${query}`);
  if (!res.ok) throw await parseErrorResponse(res);
  const disposition = res.headers.get('Content-Disposition') ?? '';
  const filename = /filename="?([^";]+)"?/.exec(disposition)?.[1] ?? `omp-${id}.json`;
  return { filename, blob: await res.blob() };
}

/** 应用并重载：固定快照后刷新 provider 目录并逐会话 reload；202 受理制。 */
export async function applyContainerOmpConfig(
  containerId: string,
  ompConfigId?: string,
): Promise<Schemas['OMPApplyResponse']> {
  const body = ompConfigId === undefined ? {} : { ompConfigId };
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(containerId)}/omp-config`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  return readJson(res);
}

export async function getContainerOmpConfigStatus(
  containerId: string,
  operationId?: string,
): Promise<OmpApplyStatus> {
  const query = operationId ? `?operationId=${encodeURIComponent(operationId)}` : '';
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(containerId)}/omp-config${query}`));
}

// 便于页面统一 import：把 ApiError 类型再导出一次
export type { ApiError };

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
