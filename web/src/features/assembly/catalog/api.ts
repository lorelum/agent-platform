import type { Schemas } from '../../../api/client';
import { authedFetch, expectNoContent, readJson } from '../../../api/client';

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

