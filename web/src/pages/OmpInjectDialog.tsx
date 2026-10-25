import { useCallback, useEffect, useRef, useState } from 'react';
import { type Schemas, withNetworkGuard } from '../api/client';
import { applyContainerOmpConfig, getContainer, getContainerOmpConfigStatus, listAllContainers, type OmpApplyStatus, type OmpConfigProfile } from '../api/endpoints';
import { Dialog, ErrorBanner, Field, Icon, InfoBanner, Loading, SelectMenu, StatusBadge } from '../ui';

export default function OmpInjectDialog({ profile, onCancel }: { profile: OmpConfigProfile; onCancel: () => void }) {
  const [containers, setContainers] = useState<Schemas['ContainerSummary'][] | null>(null);
  const [selected, setSelected] = useState('');
  const [error, setError] = useState<unknown>(null);
  useEffect(() => { void withNetworkGuard(listAllContainers).then(setContainers).catch(setError); }, []);
  return <Dialog title={`注入容器 · ${profile.name}`} onDismiss={onCancel}>
    <div className="stack">
      <ErrorBanner error={error} />
      {containers === null ? <Loading label="读取容器…" /> : <SelectMenu ariaLabel="OMP 目标容器" value={selected} onChange={setSelected} searchable placeholder="选择容器（含非 running，可查看绑定与状态）" options={containers.map((item) => ({ value: item.id, label: item.name || item.id, note: item.status }))} />}
      {selected !== '' ? <OmpTarget key={selected} id={selected} configId={profile.id} /> : null}
    </div>
  </Dialog>;
}

// 详情与刷新回调属于同一次目标选择；迟到的旧目标响应只能更新已卸载的子树。
function OmpTarget({ id, configId }: { id: string; configId: string }) {
  const [detail, setDetail] = useState<Schemas['ContainerDetail'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const refresh = useCallback(async () => {
    setDetail(await withNetworkGuard(() => getContainer(id)));
  }, [id]);
  useEffect(() => {
    let cancelled = false;
    void withNetworkGuard(() => getContainer(id))
      .then((next) => { if (!cancelled) setDetail(next); })
      .catch((err) => { if (!cancelled) setError(err); });
    return () => { cancelled = true; };
  }, [id]);
  return <>
    <ErrorBanner error={error} />
    {detail !== null ? <OmpConfigCard detail={detail} configId={configId} onChanged={refresh} /> : null}
  </>;
}
/**
 * OMP 配置应用与逐阶段结果（#321）。应用允许中断任务：文件到位 → 刷新目标 provider
 * 目录 → 逐会话原生 reload；不重启共享 Paseo/Pod，不自动换模或重放 turn。
 */
function OmpConfigCard({ detail, configId, onChanged }: {
  detail: Schemas['ContainerDetail'];
  configId: string;
  onChanged: () => Promise<void>;
}) {
  const [status, setStatus] = useState<OmpApplyStatus | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [confirmed, setConfirmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [applying, setApplying] = useState(false);
  const [pollTimedOut, setPollTimedOut] = useState(false);
  const busyRef = useRef(false);

  const fetchStatus = useCallback(async () => {
    setStatus(await withNetworkGuard(() => getContainerOmpConfigStatus(detail.id)));
  }, [detail.id]);

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      try {
        const next = await withNetworkGuard(() => getContainerOmpConfigStatus(detail.id));
        if (cancelled) return;
        setStatus(next);
        if (next.status === 'applying') setApplying(true);
      } catch (err) {
        if (!cancelled) setLoadError(err);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [detail.id]);

  useEffect(() => {
    if (!applying) return;
    let cancelled = false;
    const startedAt = Date.now();
    const timer = setInterval(() => {
      if (cancelled) return;
      if (Date.now() - startedAt > 5 * 60_000) {
        clearInterval(timer);
        setApplying(false);
        setPollTimedOut(true);
        return;
      }
      void (async () => {
        try {
          const next = await withNetworkGuard(() => getContainerOmpConfigStatus(detail.id));
          if (cancelled) return;
          setStatus(next);
          if (next.status !== 'none' && next.status !== 'applying') {
            clearInterval(timer);
            setApplying(false);
            void onChanged();
          }
        } catch {
          /* 单次读取失败继续；持续失败由超时兜底 */
        }
      })();
    }, 2000);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [applying, detail.id]);

  async function onApply() {
    if (busyRef.current) return;
    setError(null);
    setNotice(null);
    setPollTimedOut(false);
    busyRef.current = true;
    setBusy(true);
    try {
      const accepted = await withNetworkGuard(() =>
        applyContainerOmpConfig(detail.id, configId),
      );
      setNotice(
        `已受理（${accepted.status}）：config ${accepted.ompConfigId} · version ${accepted.version}。文件到位后刷新目录并逐会话 reload。`,
      );
      setApplying(true);
      setConfirmed(false);
      await onChanged();
      await fetchStatus();
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  const result = status?.result ?? null;
  const ompInstalled = detail.omp !== undefined || detail.resident?.combination?.agents.omp !== undefined;

  return (
    <section className="card">
      <div className="section-head">
        <h3>OMP 配置与重载</h3>
        <button
          type="button"
          className="btn btn-small"
          onClick={() => {
            setLoadError(null);
            void fetchStatus().catch(setLoadError);
          }}
        >
          <Icon name="refresh" size={14} /> 刷新状态
        </button>
      </div>
      <ErrorBanner error={loadError ?? error} />
      {notice !== null ? <InfoBanner title="应用结果">{notice}</InfoBanner> : null}
      {pollTimedOut ? (
        <div className="banner warning" role="alert">
          轮询超过 5 分钟仍未到终态；下方为最后一次读取结果，请手动刷新。不会自动重建环境。
        </div>
      ) : null}

      {detail.omp !== undefined ? (
        <div className="field-grid">
          <Field label="已应用配置"><span className="mono">{detail.omp.configId}</span></Field>
          <Field label="快照版本">{detail.omp.version}</Field>
          <Field label="应用时间（UTC）">{detail.omp.appliedAt}</Field>
          <Field label="config SHA-256"><span className="mono">{detail.omp.configSHA256}</span></Field>
          <Field label="models SHA-256"><span className="mono">{detail.omp.modelsSHA256}</span></Field>
        </div>
      ) : (
        <p className="muted">该实例还没有已应用的 OMP 配置快照。选择配置后应用会把该版内容固定为实例快照。</p>
      )}

      {status === null ? null : (
        <div className="stack">
          <div className="row">
            <span>应用状态</span>
            <StatusBadge value={status.status} />
            {status.status !== 'none' ? (
              <span className="muted">
                配置 <span className="mono">{status.ompConfigId ?? '—'}</span> · version {status.version ?? '—'} · {status.at ?? '—'}（UTC）
              </span>
            ) : null}
          </div>
          {status.failedReason ? <div className="banner warning" role="alert">失败/未知原因：{status.failedReason}</div> : null}
          {result !== null ? (
            <>
              <div className="field-grid">
                <Field label="文件投射">
                  <span className="row">
                    <StatusBadge value={result.file.status} />
                    {result.file.reason ? <span className="muted">{result.file.reason}</span> : null}
                  </span>
                </Field>
                <Field label="Provider 目录刷新">
                  <span className="row">
                    <StatusBadge value={result.discovery.status} />
                    {result.discovery.reason ? <span className="muted">{result.discovery.reason}</span> : null}
                  </span>
                </Field>
                <Field label="本次 config SHA-256"><span className="mono">{result.configSHA256}</span></Field>
                <Field label="本次 models SHA-256"><span className="mono">{result.modelsSHA256}</span></Field>
              </div>
              <div className="section-head"><h4>按 cwd 刷新的目录</h4></div>
              {result.directories.length === 0 ? (
                <p className="muted">没有已确认的目录刷新结果；请查看文件与枚举阶段状态。</p>
              ) : (
                <div className="table-scroll">
                  <table className="table">
                    <thead><tr><th>cwd</th><th>状态</th><th>原因</th></tr></thead>
                    <tbody>
                      {result.directories.map((entry, index) => (
                        <tr key={`${entry.cwd}-${index}`}>
                          <td className="mono">{entry.cwd}</td>
                          <td><StatusBadge value={entry.status} /></td>
                          <td>{entry.reason ?? '—'}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
              <div className="section-head"><h4>逐会话 reload</h4></div>
              {result.sessions.length === 0 ? (
                <p className="muted">
                  {result.discovery.status === 'succeeded'
                    ? '未发现目标 OMP provider 会话；目录刷新结果仍需单独确认。'
                    : '尚未完成目标会话枚举，无法确认是否存在匹配会话。'}
                </p>
              ) : (
                <div className="table-scroll">
                  <table className="table">
                    <thead><tr><th>agentId</th><th>cwd</th><th>状态</th><th>原因</th></tr></thead>
                    <tbody>
                      {result.sessions.map((entry, index) => (
                        <tr key={`${entry.agentId}-${index}`}>
                          <td className="mono">{entry.agentId}</td>
                          <td className="mono">{entry.cwd}</td>
                          <td><StatusBadge value={entry.status} /></td>
                          <td>{entry.reason ?? '—'}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </>
          ) : status.status === 'applying' ? (
            <Loading label="应用进行中：等待文件、目录刷新与逐会话 reload 结果…" />
          ) : null}
        </div>
      )}

      {!ompInstalled ? (
        <div className="banner warning" role="alert">
          未安装 OMP。请先到容器详情整组更新运行组合；注入不会安装程序。
        </div>
      ) : null}
      <div className="banner warning">
        执行期间不要同时创建、归档或删除相关会话；列表不是事务快照，原生 reload 会让已归档会话恢复为未归档，
        无法完全消除归档竞争。失败不会自动重建环境。
      </div>
      <label className="confirm-check">
        <input type="checkbox" checked={confirmed} disabled={busy || applying} onChange={(event) => setConfirmed(event.target.checked)} />
        我接受目标 OMP 会话的进行中 turn 可能被中断，并会在应用期间避免创建/归档/删除相关会话。
      </label>
      <div className="row">
        <button
          type="button"
          className="btn btn-danger"
          onClick={() => void onApply()}
          disabled={busy || applying || !confirmed || detail.status !== 'running' || !ompInstalled}
        >
          <Icon name={busy || applying ? 'refresh' : 'power'} size={14} className={busy || applying ? 'spin' : undefined} />
          {applying ? '应用中…' : '应用并重载'}
        </button>
        {detail.status !== 'running' ? <span className="muted">只有 running 容器可应用（released 需先唤醒）。</span> : null}
      </div>
    </section>
  );
}
