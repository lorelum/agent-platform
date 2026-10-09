// API 客户端层（#137）：fetch wrapper——Bearer token 注入 + 统一错误解析。
//
// 响应解析纪律（按端点区分，不统一按 JSON 处理；具体见 endpoints.ts）：
// - 204 无 body 不得调用 response.json()（login / profile delete）
// - logs 为 text/plain，用 response.text()
// - gateway health 的 503 仍解析 body（GatewayHealthView 脱敏详情）
// - 其余错误统一按 ErrorResponse {error:{code,message,traceId}} 解析呈现
import { clearToken, getStoredToken } from '../auth';
import { navigate } from '../router';
import type { components } from './types';

export type Schemas = components['schemas'];
export type GatewayProtocol = components['parameters']['GatewayProtocol'];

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
export function errorFromBody(res: Response, body: unknown): ApiError {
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
  if (code === 'GATEWAY_CONFIG_WRITE_UNKNOWN') message = '保存结果未知：实际配置可能已变更。草稿已保留，请刷新核验，不要自动重试。';
  return new ApiError(res.status, code, message, traceId);
}

/**
 * 带 Bearer 注入的底层 fetch。不解析、不抛 HTTP 错——解析纪律由调用方
 * （endpoints.ts）按端点选择。唯一例外：401 时清凭证并跳登录页
 * （token 失效没有留在受保护页面的意义），随后仍返回响应供调用方呈现错误。
 */
export async function authedFetch(path: string, init?: RequestInit): Promise<Response> {
  const token = getStoredToken();
  const headers = new Headers(init?.headers);
  if (token) headers.set('Authorization', `Bearer ${token}`);
  const res = await fetch(path, { cache: 'no-store', ...init, headers });
  if (res.status === 401) {
    clearToken();
    navigate('/login');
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
