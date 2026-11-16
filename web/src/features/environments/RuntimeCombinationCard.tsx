import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, ErrorBanner, Field, Loading } from '../../shared/ui';

type Check = Schemas['ResidentUpdateCheck'];
const STATE_LABELS: Record<Schemas['ResidentObservation']['state'], string> = {
  accepted: '目标已受理，尚未观察到部署采用', updating: '更新中，等待目标 Pod 与运维连接',
  complete: '目标 Pod 与匹配运维连接已确认', failed: '更新失败',
  maintenance_required: '旧布局，需先走维护流程', released: '已释放；目标尚未经运行验证',
};
const REASONS: Record<string, string> = {
  scale_down_not_observed: '仍有 Pod 或部署副本未归零；未唤醒，也不能宣称已经停止',
  image_pull_failed: '镜像拉取失败', crash_loop: '容器反复退出', container_exit: '容器异常退出',
  container_start_failed: '容器启动失败', pod_failed: 'Pod 失败', progress_deadline_exceeded: '部署进度超时',
};

export function RuntimeCombinationCard({ detail }: {
  detail: Pick<Schemas['ContainerDetail'], 'id' | 'agents' | 'resident' | 'version'>;
}) {
  const { id } = detail;
  const combination = detail.resident?.combination;
  const client = useQueryClient();
  const [updating, setUpdating] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [request, setRequest] = useState<{ path: string; init: RequestInit; check: Check } | null>(null);
  const [check, setCheck] = useState<Check | null>(null);
  const [checking, setChecking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const observation = useQuery({
    queryKey: ['resident-observation', id, detail.version],
    queryFn: async () => {
      const result = await readJson<Schemas['ResidentObservation']>(await authedFetch(`/v1/containers/${id}/runtime-update-status`));
      if (result.revision !== detail.version) void client.invalidateQueries({ queryKey: ['environment', id] });
      return result;
    },
    retry: false,
    refetchOnWindowFocus: false,
    refetchInterval: (query) => !query.state.error && ['accepted', 'updating'].includes(query.state.data?.state ?? '') ? 3000 : false,
    refetchIntervalInBackground: false,
  });
  const actual = observation.data?.revision === detail.version ? observation.data : undefined;
  const target = request?.check ?? check;
  const stale = !request && target?.revision !== detail.version;
  const maintenance = !combination || check?.maintenanceRequired;

  async function checkLatest(clearError = true) {
    setChecking(true); setCheck(null); setConfirmed(false);
    if (clearError) setError(null);
    try {
      const result = await readJson<Check>(await authedFetch(`/v1/containers/${id}/runtime-update-check`));
      setCheck(result);
      if (result.revision !== detail.version) await client.invalidateQueries({ queryKey: ['environment', id] });
    } catch (err) { setError(err); }
    finally { setChecking(false); }
  }

  async function update() {
    if (!target) return;
    setBusy(true); setError(null);
    try {
      const pending = request ?? {
        path: `/v1/containers/${id}/runtime-update`,
        init: {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Idempotency-Key': crypto.randomUUID() },
          body: JSON.stringify({ revision: target.revision, maintenance: false, target: target.target }),
        },
        check: target,
      };
      setRequest(pending);
      await readJson(await authedFetch(pending.path, pending.init));
      setRequest(null); setCheck(null); setUpdating(false);
      await client.invalidateQueries({ queryKey: ['environment', id] });
      void client.invalidateQueries({ queryKey: ['resident-observation', id] });
    } catch (err) {
      if (err instanceof ApiError && err.status >= 400 && err.status < 500) {
        setRequest(null); setConfirmed(false); setCheck(null); setUpdating(false);
        setError(err);
        await client.invalidateQueries({ queryKey: ['environment', id] });
        if (err.status === 409) await checkLatest(false);
      } else { setError(err); }
    } finally { setBusy(false); }
  }

  return <section className="card stack">
    <div className="section-head"><h3>运行组合</h3><button className="btn" disabled={observation.isFetching} onClick={() => void observation.refetch()}>刷新运行结果</button></div>
    <ErrorBanner error={updating ? null : error} />
    <div className="env-facts">
      <Field label="保存的 Agent 选集">{detail.agents?.length ? detail.agents.join(' + ') : '—'}</Field>
      <Field label="保存的目标">{combination ? `${combination.base.repository}:${combination.base.tag}` : '旧布局，尚无拆分目标'}</Field>
      {combination ? Object.entries(combination.agents).map(([agent, image]) => <Field key={agent} label={`${agent} 目标`}>{image ? `${image.repository}:${image.tag}` : '—'}</Field>) : null}
    </div>
    <ErrorBanner error={observation.error} />
    {observation.isPending ? <Loading /> : actual ? <div className="stack">
      <p>{STATE_LABELS[actual.state]}{actual.reason && REASONS[actual.reason] ? `：${REASONS[actual.reason]}` : actual.state === 'failed' && actual.reason ? `：${actual.reason}` : ''}</p>
      <p className="muted">实际 Pod：{actual.pods.length}；非终止 Ready Pod：{actual.readyPods}；部署期望副本：{actual.desiredReplicas}。Ready 或 IPC 不保证 Paseo 会话、装配或推理可用；失败不自动回滚。</p>
      {actual.pods.length ? <details className="env-disclosure"><summary>查看实际 Pod 与镜像</summary><div className="env-disclosure-body">{actual.pods.map((pod) => <div key={pod.uid}><strong>{pod.name}</strong><p className="muted">{pod.uid} · {pod.target ? '目标镜像' : '非目标镜像'} · {pod.ready ? 'Ready' : '未 Ready'}{pod.terminating ? ' · 终止中' : ''}</p><ul>{Object.entries(pod.images).map(([name, image]) => <li key={name}>{name}：<code>{image}</code></li>)}</ul></div>)}</div></details> : null}
    </div> : null}
    {maintenance ? <p className="muted">旧布局或资源事实不完整，需按运维手册先核实原卷与身份，再显式维护切换；普通更新不自动迁移。</p> : null}
    <div className="row"><button className="btn" disabled={checking || busy || !!request} onClick={() => void checkLatest()}>{checking ? '检查中…' : '检查更新'}</button>
      {request || check?.status === 'available' && !maintenance ? <button className="btn" disabled={busy || checking || stale} onClick={() => { setUpdating(true); setConfirmed(false); }}>{request ? '重试原更新' : '更新到最新成功发布'}</button> : null}
    </div>
    {check ? <p>{check.status === 'no_update' ? '当前保存镜像与最新成功发布一致；不代表实际运行已经采用。' : `最新成功发布：${check.release.tag}`}{stale ? ' 实例已变化，请重新检查。' : ''} <a href={check.release.url} target="_blank" rel="noreferrer">发布证据</a></p> : !checking && !request ? <p className="muted">尚未检查最新成功发布；页面访问不会触发发布查询。</p> : null}
    {updating && target ? <Dialog title={request ? '重试原更新' : '更新运行组合'} onDismiss={() => setUpdating(false)} dismissDisabled={busy}><div className="stack">
      <p>更新基座和已选 Agent 将重建 Pod，可能中断 Paseo 连接和活动进程；原持久数据与身份保留，未持久化文件将丢失。不承诺无损续接或自动回滚。</p>
      <p>确认修订：{target.revision}；目标发布：{target.release.tag}。released 只保存目标，保持零副本，尚未经运行验证。</p>
      <ul>{[target.target.base, ...Object.values(target.target.agents)].map((image) => image ? <li key={image.repository}><code>{image.repository}:{image.tag}</code></li> : null)}</ul>
      {stale ? <p>实例已变化，请取消后重新检查并确认。</p> : null}
      {request ? <p>前次结果未确认；重试使用同一目标、修订和操作键，不追随后续发布。</p> : null}
      <ErrorBanner error={error} />
      <label className="confirm-check"><input type="checkbox" checked={confirmed} onChange={(event) => setConfirmed(event.target.checked)} />我确认中断连接，并接受未持久化文件丢失</label>
      <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setUpdating(false)}>取消</button><button className="btn btn-danger" disabled={busy || !confirmed || stale} onClick={() => void update()}>确认更新</button></div>
    </div></Dialog> : null}
  </section>;
}
