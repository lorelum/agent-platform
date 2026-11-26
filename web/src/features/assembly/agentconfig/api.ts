import type { AuthenticatedRequest, Schemas } from '../../../api/client';
import { authedFetch, expectNoContent, parseErrorResponse, readJson } from '../../../api/client';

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
  init?: AuthenticatedRequest,
): Promise<OmpApplyStatus> {
  const query = operationId ? `?operationId=${encodeURIComponent(operationId)}` : '';
  return readJson(await authedFetch(`/v1/containers/${encodeURIComponent(containerId)}/omp-config${query}`, init));
}

