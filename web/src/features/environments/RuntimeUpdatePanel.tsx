import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ArrowUpRight, CheckCircle, WarningCircle } from '@phosphor-icons/react';
import type { Schemas } from '../../api/client';
import { ApiError, authedFetch, readJson } from '../../api/client';
import { Dialog, ErrorBanner, Icon, Loading } from '../../shared/ui';

type Check = Schemas['ResidentUpdateCheck'];
const STATE_LABELS: Record<Schemas['ResidentObservation']['state'], string> = {
  accepted: '更新已受理', updating: '更新中',
  complete: 'Pod / IPC 已确认', failed: '更新失败',
  maintenance_required: '旧布局，需维护',
  released: '目标版本已保存',
};
const REASONS: Record<string, string> = {
  scale_down_not_observed: '副本尚未归零',
  bridge_target_pending: '等待 Bridge 确认目标 Pod',
  image_pull_failed: '镜像拉取失败', crash_loop: '容器反复退出', container_exit: '容器异常退出',
  container_start_failed: '容器启动失败', pod_failed: 'Pod 失败', progress_deadline_exceeded: '部署进度超时',
};

export function RuntimeUpdatePanel({ detail }: {
  detail: Pick<Schemas['ContainerDetail'], 'id' | 'resident' | 'status' | 'version'>;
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
    queryKey: ['resident-observation', id, detail.version, detail.status],
    queryFn: async () => {
      const result = await readJson<Schemas['ResidentObservation']>(await authedFetch(`/v1/containers/${id}/runtime-update-status`));
      if (result.revision !== detail.version) void client.invalidateQueries({ queryKey: ['environment', id] });
      return result;
    },
    retry: false,
    refetchOnWindowFocus: false,
    refetchInterval: ({ state }) => {
      const pending = state.data?.state === 'accepted' || state.data?.state === 'updating';
      if (!state.error) return pending ? 3000 : false;
      return (detail.status === 'creating' || pending) &&
        state.error instanceof ApiError && state.error.code === 'RUNTIME_OBSERVATION_UNAVAILABLE' ? 3000 : false;
    },
    refetchIntervalInBackground: false,
  });
  const actual = observation.data?.revision === detail.version ? observation.data : undefined;
  const observationLabel = actual?.state === 'accepted' && detail.status === 'creating'
    ? '等待运行资源就绪'
    : actual && STATE_LABELS[actual.state];
  const target = request?.check ?? check;
  const stale = !request && target?.revision !== detail.version;
  const maintenance = !combination || check?.maintenanceRequired;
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
    if (!target) return;
    setBusy(true); setError(null);
    try {
      const pending = request ?? {
        path: `/v1/containers/${id}/runtime-update`,
        init: {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', 'Idempotency-Key': crypto.randomUUID() },
          body: JSON.stringify({ revision: target.revision, target: target.target }),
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

  return <div className="env-runtime stack" role="group" aria-label="运行版本">
    <div className="section-head">
      <div className="row">
        <span className="resource-meta">运行版本</span>
        {actual ? <strong className="env-runtime-state">{observationLabel}{actual.reason && REASONS[actual.reason] ? `：${REASONS[actual.reason]}` : actual.state === 'failed' && actual.reason ? `：${actual.reason}` : ''}</strong> : null}
      </div>
      <div className="env-actions">
        {check ? <span role="status" className="badge env-runtime-release" data-state={stale || maintenance ? 'warning' : check.status}>
          {stale || maintenance ? <WarningCircle size={14} aria-hidden="true" /> : check.status === 'no_update' ? <CheckCircle size={14} aria-hidden="true" /> : <ArrowUpRight size={14} aria-hidden="true" />}
          {stale ? '需重新检查' : maintenance ? '需维护' : check.status === 'no_update' ? '与登记候选一致' : '有新候选'} · {check.target.base.tag}
        </span> : null}
        <button className="btn btn-small" disabled={observation.isFetching} onClick={() => void observation.refetch()}>刷新运行结果</button>
        <button className="btn btn-small" disabled={!combination || checking || busy || !!request} onClick={() => void checkLatest()}>{checking ? '检查中…' : '检查更新'}</button>
        {request || check?.status === 'available' && !maintenance ? <button className="btn btn-small" disabled={busy || checking || stale} onClick={() => { setUpdating(true); setConfirmed(false); }}>{request ? '重试原更新' : '更新到登记候选'}</button> : null}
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
    {maintenance ? <div className="banner banner-warning" role="status"><Icon name="alert" /><span>{!combination ? '一体式布局已停止支持迁移、更新与恢复；原数据和身份不会自动删除。' : '资源事实不完整，不能直接更新；需核实原卷和身份。'}</span></div> : null}
    {updating && target ? <Dialog title={request ? '重试原更新' : '更新运行组合'} onDismiss={() => setUpdating(false)} dismissDisabled={busy}><div className="stack">
      <div className="banner banner-warning" role="status"><Icon name="alert" /><span>更新可能重建 Pod，中断连接和正在运行的进程。持久数据与身份会保留，临时文件可能丢失；不保证会话能继续，失败后不会自动恢复旧版本。</span></div>
      <div className="banner banner-warning" role="status"><Icon name="alert" /><span>如果提交时环境仍已释放，只保存新版本，不会启动环境；如果环境已经运行，则可能重建并中断连接。</span></div>
      <p>目标 {target.target.base.tag}</p>
      <ul>{[target.target.base, ...Object.values(target.target.agents)].map((image) => image ? <li key={image.repository}><span className="mono">{image.repository}:{image.tag}</span></li> : null)}</ul>
      {stale ? <p>环境已变化，请取消后重新检查。</p> : null}
      {request ? <p>前次结果未确认，将以原目标和操作键重试。</p> : null}
      <ErrorBanner error={error} />
      <label className="confirm-check"><input type="checkbox" checked={confirmed} onChange={(event) => setConfirmed(event.target.checked)} />确认可能中断连接，并接受未持久化文件丢失</label>
      <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setUpdating(false)}>取消</button><button className="btn btn-danger" disabled={busy || !confirmed || stale} onClick={() => void update()}>确认更新</button></div>
    </div></Dialog> : null}
  </div>;
}
