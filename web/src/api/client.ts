// Responses retain endpoint-specific parsing: JSON, 204, logs, and health.
import type { components } from './types';

export type Schemas = components['schemas'];
export type GatewayProtocol = components['parameters']['GatewayProtocol'];
export type Agent = Schemas['ResidentAgent']['id'];

/** 后端结构化错误（ErrorResponse envelope）。 */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string | null;
  readonly traceId: string | null;

  constructor(status: number, code: string | null, message: string, traceId: string | null) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.traceId = traceId;
  }
}

/** unknown 窄化守卫：普通对象（非 null / 非数组）。 */
export function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

/** 把非 2xx 响应解析为 ApiError；body 非 ErrorResponse 时回退 HTTP 概览，不抛解析错。 */
export async function parseErrorResponse(res: Response): Promise<ApiError> {
  let body: unknown = null;
  try {
    body = await res.json();
  } catch {
    // body 非 JSON / 无 body：保留 HTTP 概览
  }
  return errorFromBody(res, body);
}

/** 由已读取的 body 构造 ApiError（body 已消费的响应不得二次读取——body 双读会抛错丢失结构化错误）。 */
function errorFromBody(res: Response, body: unknown): ApiError {
  let code: string | null = null;
  let message = `HTTP ${res.status} ${res.statusText || '(no status text)'}`;
  let traceId: string | null = null;
  if (isRecord(body) && isRecord(body.error)) {
    if (typeof body.error.code === 'string') code = body.error.code;
    if (typeof body.error.message === 'string' && body.error.message !== '') {
      message = body.error.message;
    }
    if (typeof body.error.traceId === 'string') traceId = body.error.traceId;
  }
  if (code === 'GATEWAY_CONFIG_WRITE_UNKNOWN')
    message = '保存结果未知：实际配置可能已变更。草稿已保留，请刷新核验，不要自动重试。';
  return new ApiError(res.status, code, message, traceId);
}

export type AuthenticatedRequest = RequestInit & { scope?: 'owned' | 'management' };

let adminSession = false;

/** Synchronizes whether the active signed-in session has admin privileges for implicit management scope. */
export function setAdminSession(isAdmin: boolean) {
  adminSession = isAdmin;
}

/** Cookie authentication stays same-origin; background reads keep their original access scope. */
export async function authedFetch(path: string, { scope, ...init }: AuthenticatedRequest = {}): Promise<Response> {
  const route = window.location.hash.slice(1);
  const queryAt = route.indexOf('?');
  const routeQuery = new URLSearchParams(queryAt < 0 ? '' : route.slice(queryAt + 1));
  const headers = new Headers(init.headers);
  const management =
    scope === 'management' ||
    (scope === undefined && adminSession && routeQuery.get('scope') === 'management');
  if (management) {
    headers.set('X-AP-Context', 'management');
    const worker = /^\/environments\/([^/?]+)$/.exec(route.split('?')[0]);
    if (worker && (init.method ?? 'GET').toUpperCase() === 'GET') {
      const url = new URL(path, window.location.origin);
      if (url.pathname !== '/v1/containers' && !url.pathname.startsWith('/v1/containers/')) {
        url.searchParams.set('workerId', decodeURIComponent(worker[1]));
        path = url.pathname + url.search;
      }
    }
  }
  const res = await fetch(path, { cache: 'no-store', credentials: 'same-origin', ...init, headers });
  if (res.status === 401) {
    window.dispatchEvent(new Event('ap-session-expired'));
  }
  return res;
}

/** 2xx → JSON 解析为 T；非 2xx → ApiError。 */
export async function readJson<T>(res: Response): Promise<T> {
  if (!res.ok) throw await parseErrorResponse(res);
  return (await res.json()) as T;
}

/** 仅接受 204（无 body，禁调 json()）；非 204 → ApiError。 */
export async function expectNoContent(res: Response): Promise<void> {
  if (res.status === 204) return;
  throw await parseErrorResponse(res);
}

/** 2xx → text（logs 等 text/plain 端点）；非 2xx → ApiError。 */
export async function readText(res: Response): Promise<string> {
  if (!res.ok) throw await parseErrorResponse(res);
  return res.text();
}

/** 网络/中断层错误统一包一层，页面只catch ApiError 形状。 */
export async function withNetworkGuard<T>(fn: () => Promise<T>): Promise<T> {
  try {
    return await fn();
  } catch (err) {
    if (err instanceof ApiError) throw err;
    throw new ApiError(0, null, `网络请求失败：${err instanceof Error ? err.message : String(err)}`, null);
  }
}

/** GET JSON helper wrapped with authedFetch, readJson, and network error normalization. */
export function apiGet<T>(path: string, init?: AuthenticatedRequest): Promise<T> {
  return withNetworkGuard(async () => readJson<T>(await authedFetch(path, init)));
}

/** JSON mutation helper wrapped with authedFetch, Content-Type, 204/JSON handling, and network error normalization. */
export function apiSend<T = void>(
  path: string,
  method: string,
  body?: unknown,
  init: AuthenticatedRequest = {},
): Promise<T> {
  return withNetworkGuard(async () => {
    const headers = new Headers(init.headers);
    if (body !== undefined && !headers.has('Content-Type')) {
      headers.set('Content-Type', 'application/json');
    }
    const res = await authedFetch(path, {
      ...init,
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : init.body,
    });
    if (res.status === 204) return undefined as T;
    return readJson<T>(res);
  });
}

/** DELETE 204 helper wrapped with authedFetch, expectNoContent, and network error normalization. */
export function apiDelete(path: string, init: AuthenticatedRequest = {}): Promise<void> {
  return withNetworkGuard(async () => {
    await expectNoContent(await authedFetch(path, { ...init, method: 'DELETE' }));
  });
}
