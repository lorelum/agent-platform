import { queryOptions } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { authedFetch, readJson, readText, withNetworkGuard } from '../../api/client';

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
async function listAllContainers(): Promise<Schemas['ContainerSummary'][]> {
  const items: Schemas['ContainerSummary'][] = [];
  let pageToken: string | undefined;
  do {
    const page = await listContainers({ pageToken, pageSize: 100 });
    items.push(...page.items);
    pageToken = page.next_page_token || undefined;
  } while (pageToken !== undefined);
  return items;
}

export const injectionTargets = queryOptions({
  queryKey: ['containers', 'injection-targets'],
  queryFn: () => withNetworkGuard(listAllContainers),
});

export async function getContainer(id: string): Promise<Schemas['ContainerDetail']> {
  const res = await authedFetch(`/v1/containers/${encodeURIComponent(id)}`);
  return readJson(res);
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

