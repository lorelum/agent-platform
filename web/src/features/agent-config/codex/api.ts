import type { AuthenticatedRequest, Schemas } from '@/api/client';
import { authedFetch, expectNoContent, readJson } from '@/api/client';
import { providedModels } from '@/features/agent-config/provided-models';
import { slugifyId } from '@/lib/slug';
import { DEFAULT_CONTEXT_WINDOW, DEFAULT_REASONING_LEVELS } from './catalog-model';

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

/** Read the latest activation, or the exact receipt when an operation ID is supplied. */
export async function getCatalogActivationStatus(
  containerId: string,
  operationId?: string,
  init?: AuthenticatedRequest,
): Promise<Schemas['CatalogActivationStatus']> {
  const query = operationId ? `?operationId=${encodeURIComponent(operationId)}` : '';
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(containerId)}/catalog-profile${query}`, init);
  return readJson(res);
}

/**
 * One-click helper for newcomers: pull available models from the active responses
 * gateway upstream and create a ready-to-use default Codex catalog profile.
 */
export async function createDefaultCodexCatalog(activeAlias: string): Promise<Schemas['CatalogProfile']> {
  const { models } = await providedModels(activeAlias, 'responses');
  const uniqueIds = [...new Set(models.map((m) => m.id.trim()).filter(Boolean))].slice(0, 12);
  if (uniqueIds.length === 0) {
    throw new Error('当前网关上游尚未返回可用模型，请先手动新建目录或检查上游配置。');
  }
  const entries = uniqueIds.map((model) => ({
    model,
    displayName: model,
    contextWindow: DEFAULT_CONTEXT_WINDOW,
    reasoningLevels: [...DEFAULT_REASONING_LEVELS],
    defaultReasoning: 'high',
    supportsImages: true,
  }));
  return createProfile({
    id: slugifyId(`codex-${activeAlias}`, 'codex'),
    framework: 'codex',
    name: `${activeAlias} 默认目录`,
    upstreamAlias: activeAlias,
    data: { entries },
  });
}

