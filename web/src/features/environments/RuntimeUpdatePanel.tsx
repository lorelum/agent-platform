import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ArrowUpRight, CheckCircle, WarningCircle } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, ErrorBanner, Icon, Loading } from '../../shared/ui';

type Combination = Schemas['ResidentCombination'];
type Check = Schemas['ResidentUpdateCheck'];
type UpdateAction = 'update' | 'switch' | 'rollback';
const STATE_LABELS: Record<Exclude<Schemas['ResidentObservation']['state'], 'released'>, string> = {
  accepted: '更新已受理', updating: '更新中',
  complete: 'Pod / IPC 已确认', failed: '更新失败',
  maintenance_required: '旧布局，需维护',
};
const REASONS: Record<string, string> = {
  unsupported_paseo_mode: '旧 Paseo 组合需通过原控制面回退',
  scale_down_not_observed: '副本尚未归零',
  image_pull_failed: '镜像拉取失败', crash_loop: '容器反复退出', container_exit: '容器异常退出',
  container_start_failed: '容器启动失败', pod_failed: 'Pod 失败', progress_deadline_exceeded: '部署进度超时',
};

export function RuntimeUpdatePanel({ detail }: {
  detail: Pick<Schemas['ContainerDetail'], 'id' | 'agents' | 'resident' | 'version'>;
}) {
  const { id } = detail;
  const combination = detail.resident?.combination;
  const client = useQueryClient();
  const [updating, setUpdating] = useState<UpdateAction | null>(null);
  const [confirmed, setConfirmed] = useState(false);
  const [request, setRequest] = useState<{ path: string; init: RequestInit; combination: Combination; action: UpdateAction } | null>(null);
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
  const action = request?.action ?? updating ?? 'update';
  const rollingBack = action === 'rollback';
  const switching = action === 'switch';
  const target = request?.combination ?? (rollingBack ? check?.rollbackTarget : switching ? check?.switchTarget : check?.target);
  const stale = !request && check?.revision !== detail.version;
  const maintenance = !combination || actual?.state === 'maintenance_required' || check?.maintenanceRequired;
  const savedImages = combination ? Object.entries({ 基座: combination.base, ...combination.agents }) : [];
  const showSavedTarget = !actual || actual.pods.length === 0 || actual.pods.some((pod) => !pod.target);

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
    if (!target || (!request && !check)) return;
    setBusy(true); setError(null);
    try {
      const pending = request ?? {
        path: `/v1/containers/${id}/runtime-update`,
        init: {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Idempotency-Key': crypto.randomUUID() },
          body: JSON.stringify({ revision: check?.revision, target, action }),
        },
        combination: target,
        action,
      };
      setRequest(pending);
      await readJson(await authedFetch(pending.path, pending.init));
      setRequest(null); setCheck(null); setUpdating(null);
      await client.invalidateQueries({ queryKey: ['environment', id] });
      void client.invalidateQueries({ queryKey: ['resident-observation', id] });
    } catch (err) {
      if (err instanceof ApiError && err.status >= 400 && err.status < 500) {
        setRequest(null); setConfirmed(false); setCheck(null); setUpdating(null);
        setError(err);
        await client.invalidateQueries({ queryKey: ['environment', id] });
        if (err.status === 409) await checkLatest(false);
      } else { setError(err); }
    } finally { setBusy(false); }
  }

  return <div className="env-runtime stack" role="group" aria-label="运行版本">
    <div className="section-head">
      <div className="row">
        <span className="resource-meta">运行版本</span>
        {actual && actual.state !== 'released' ? <strong className="env-runtime-state">{STATE_LABELS[actual.state]}{actual.reason && REASONS[actual.reason] ? `：${REASONS[actual.reason]}` : actual.state === 'failed' && actual.reason ? `：${actual.reason}` : ''}</strong> : null}
      </div>
      <div className="env-actions">
        {check ? <span role="status" className="badge env-runtime-release" data-state={stale || maintenance ? 'warning' : check.status}>
          {stale || maintenance ? <WarningCircle size={14} aria-hidden="true" /> : check.status === 'no_update' ? <CheckCircle size={14} aria-hidden="true" /> : <ArrowUpRight size={14} aria-hidden="true" />}
          {stale ? '需重新检查' : maintenance ? '需维护' : check.status === 'no_update' ? '无可用更新' : '有新候选'} · {check.target.base.tag}
        </span> : null}
        <button className="btn btn-small" disabled={observation.isFetching} onClick={() => void observation.refetch()}>刷新运行结果</button>
        <button className="btn btn-small" disabled={!combination || checking || busy || !!request} onClick={() => void checkLatest()}>{checking ? '检查中…' : '检查更新'}</button>
        {request || check?.status === 'available' && !maintenance ? <button className="btn btn-small" disabled={busy || checking || stale} onClick={() => { setUpdating('update'); setConfirmed(false); }}>{request ? '重试原操作' : '更新到登记候选'}</button> : null}
        {!request && check?.switchTarget && !stale && !maintenance ? <button className="btn btn-small" onClick={() => { setUpdating('switch'); setConfirmed(false); }}>切换到中央 Paseo</button> : null}
        {!request && check?.rollbackTarget && !stale && !maintenance ? <button className="btn btn-small" onClick={() => { setUpdating('rollback'); setConfirmed(false); }}>回退到独立模式</button> : null}
      </div>
    </div>
    <ErrorBanner error={updating ? null : error} />
    <ErrorBanner error={observation.error} />
    {observation.isPending ? <Loading /> : null}
    <div className="env-runtime-images" aria-label="运行镜像">
      {showSavedTarget ? <div className="env-runtime-entry">
        <div className="env-runtime-identity">
          <span className="mono">{actual?.pods.length === 1 ? actual.pods[0].name : '目标镜像'}</span>
          {actual?.pods.length === 1 ? <span className="resource-meta">目标镜像</span> : null}
        </div>
        {combination ? <dl className="env-runtime-image-list">{savedImages.map(([name, image]) => image ? <div key={name}><dt>{name}</dt><dd className="mono">{image.repository}:{image.tag}</dd></div> : null)}</dl> : <span className="muted">旧布局，无拆分目标</span>}
      </div> : null}
      {actual?.pods.map((pod) => <div className="env-runtime-entry" key={pod.uid}>
        <div className="env-runtime-identity">
          <span className="mono" title={pod.uid}>{pod.name}</span>
          {!pod.ready || !pod.target || !pod.initialized || pod.terminating ? <span className="resource-meta">{[!pod.ready && '未就绪', !pod.target && '非目标镜像', !pod.initialized && '初始化中', pod.terminating && '终止中'].filter(Boolean).join(' · ')}</span> : null}
        </div>
        <dl className="env-runtime-image-list">{Object.entries(pod.images).map(([name, image]) => <div key={name}><dt>{name}</dt><dd className="mono">{image}</dd></div>)}</dl>
      </div>)}
    </div>
    {maintenance ? <div className="banner banner-warning" role="status"><Icon name="alert" /><span>{!combination ? '一体式布局已停止支持迁移、更新与恢复；原数据和身份不会自动删除。' : actual?.reason === 'unsupported_paseo_mode' ? '请使用旧控制面显式回退到独立模式。' : '资源事实不完整，需核实原卷和身份。'}</span></div> : null}
    {updating && target ? <Dialog title={request ? '重试原操作' : rollingBack ? '回退到独立模式' : switching ? '切换到中央 Paseo' : '更新运行组合'} onDismiss={() => setUpdating(null)} dismissDisabled={busy}><div className="stack">
      <div className="banner banner-warning" role="status"><Icon name="alert" /><span>更新可能重建 Pod，中断连接和正在运行的进程。持久数据与身份会保留，临时文件可能丢失；不保证会话能继续，失败后不会自动恢复旧版本。</span></div>
      <div className="banner banner-warning" role="status"><Icon name="alert" /><span>如果提交时环境仍已释放，只保存新版本，不会启动环境；如果环境已经运行，则可能重建并中断连接。</span></div>
      <p>目标 {target.base.tag}</p>
      <ul>{[target.base, ...Object.values(target.agents)].map((image) => image ? <li key={image.repository}><span className="mono">{image.repository}:{image.tag}</span></li> : null)}</ul>
      {stale ? <p>环境已变化，请取消后重新检查。</p> : null}
      {request ? <p>前次结果未确认，将以原目标和操作键重试。</p> : null}
      <ErrorBanner error={error} />
      <label className="confirm-check"><input type="checkbox" checked={confirmed} onChange={(event) => setConfirmed(event.target.checked)} />确认可能中断连接，并接受未持久化文件丢失</label>
      <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setUpdating(null)}>取消</button><button className="btn btn-danger" disabled={busy || !confirmed || stale} onClick={() => void update()}>{rollingBack ? '确认回退' : switching ? '确认切换' : '确认更新'}</button></div>
    </div></Dialog> : null}
  </div>;
}
