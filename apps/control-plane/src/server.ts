/**
 * 最小请求处理器（走通骨架）：/healthz 存活探针 + 统一错误信封。
 * 响应结构由 packages/api 的生成类型在编译期约束（openapi.yaml → gen:api），
 * 真实路由随契约实现逐步接入（modules/http）。
 */
import type { components, paths } from "@agent-platform/api";

type HealthzOk = paths["/healthz"]["get"]["responses"]["200"]["content"]["application/json"];
type ErrorBody = components["schemas"]["Error"];

export function handle(req: Request): Response {
  const url = new URL(req.url);

  if (url.pathname === "/healthz") {
    if (req.method !== "GET") {
      return error(405, "METHOD_NOT_ALLOWED", `/healthz only allows GET (got ${req.method})`);
    }
    const body: HealthzOk = { status: "ok" };
    return Response.json(body);
  }

  return error(404, "NOT_FOUND", `no route: ${req.method} ${url.pathname}`);
}

function error(status: number, code: string, message: string): Response {
  const body: ErrorBody = { code, message };
  return Response.json(body, { status });
}
