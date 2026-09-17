import { useCallback, useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import { getContainer, getContainerLogs, purgeContainer, releaseContainer } from '../api/endpoints';
import { EmptyState, ErrorBanner, Field, Icon, InfoBanner, Loading, StatusBadge, statusLabel } from '../ui';

type Accepted = { action: string; note: string };

export default function ContainerDetail({ id }: { id: string }) {
  const [detail, setDetail] = useState<Schemas['ContainerDetail'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [accepted, setAccepted] = useState<Accepted | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [confirmPurge, setConfirmPurge] = useState(false);
  const refreshInFlight = useRef(false);

  const refresh = useCallback(async () => {
    if (refreshInFlight.current) return;
    refreshInFlight.current = true;
    setLoading(true);
    setError(null);
    try {
      const next = await withNetworkGuard(() => getContainer(id));
      setDetail(next);
    } catch (err) {
      // 手动刷新失败时保留上一次详情，错误横幅已经足够表达“当前数据可能过期”。
      setError(err);
    } finally {
      setLoading(false);
      refreshInFlight.current = false;
    }
  }, [id]);

  useEffect(() => {
    setDetail(null);
    setAccepted(null);
    void refresh();
  }, [refresh]);

  async function onRelease() {
    if (busy || detail === null || detail.status === 'released' || detail.status === 'deleting') return;
    setBusy(true);
    setError(null);
    try {
      const result = await withNetworkGuard(() => releaseContainer(id));
      setAccepted({
        action: '释放已受理',
        note: `控制面返回状态：${result.status || 'accepted'}。副本将缩到 0，保留对象与 PVC。`,
      });
      await refresh();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function onPurge() {
    if (busy || detail === null || detail.status !== 'released') return;
    setBusy(true);
    setError(null);
    try {
      // purge 契约返回 202 + ContainerOperationResponse，不是 204。
      const result = await withNetworkGuard(() => purgeContainer(id));
      setConfirmPurge(false);
      setAccepted({
        action: '真删除已受理',
        note: `控制面返回状态：${result.status || 'deleting'}。对象正在删除，历史记录会保留为墓碑。`,
      });
      await refresh();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <a className="back-link" href="#/containers"><Icon name="arrow-left" size={15} /> 返回容器列表</a>
          <p className="eyebrow">Worker 详情</p>
          <h2>{detail?.name ?? id}</h2>
        </div>
        <button type="button" className="btn" onClick={() => void refresh()} disabled={loading}>
          <Icon name="refresh" size={14} className={loading ? 'spin' : undefined} /> {loading ? '刷新中…' : '刷新'}
        </button>
      </div>
      <ErrorBanner error={error} />
      {accepted !== null ? (
        <InfoBanner title={accepted.action}>
          <div>{accepted.note}</div>
          <div className="banner-meta">接口返回 202 代表已受理；页面已刷新一次，后台状态请以详情中的最新状态为准。</div>
        </InfoBanner>
      ) : null}

      {loading && detail === null ? (
        <Loading label="正在读取容器详情…" />
      ) : detail === null ? (
        <EmptyState>
          <strong>无法读取容器</strong>
          <span>请检查容器 ID 或稍后重试。</span>
        </EmptyState>
      ) : (
        <>
          <section className="card">
            <div className="section-head">
              <h3>概览</h3>
              <StatusBadge value={detail.status} />
            </div>
            <div className="field-grid">
              <Field label="名称">{detail.name}</Field>
              <Field label="ID"><span className="mono">{detail.id}</span></Field>
              <Field label="框架">{detail.framework}</Field>
              <Field label="失败原因">
                {detail.failureReason ? (
                  <span title={detail.failureReason}>
                    {statusLabel(detail.failureReason)} <span className="muted mono">({detail.failureReason})</span>
                  </span>
                ) : '—'}
              </Field>
              <Field label="期望配置 revision">{detail.version}</Field>
              {detail.runtime ? (
                <>
                  <Field label="IPC 通道"><StatusBadge value={detail.runtime.state} />（{detail.runtime.transport}）</Field>
                  <Field label="runtime 版本">{detail.runtime.runtimeVersion ?? '—'}</Field>
                  <Field label="最近心跳">{detail.runtime.lastHeartbeatAt ?? '—'}</Field>
                  <Field label="最近失败分类">{detail.runtime.lastErrorClass ?? '—'}</Field>
                </>
              ) : null}
              {detail.activitySnapshot ? (
                <>
                  <Field label="活跃 turn 数">{detail.activitySnapshot.turns ?? '未知'}</Field>
                  <Field label="通道状态"><StatusBadge value={detail.activitySnapshot.channelState} /></Field>
                </>
              ) : null}
            </div>
          </section>

          <section className="card">
            <div className="section-head">
              <h3>生命周期操作</h3>
              <span className="muted">操作完成后可手动刷新确认状态</span>
            </div>
            <div className="row">
              <button
                type="button"
                className="btn"
                onClick={() => void onRelease()}
                disabled={busy || detail.status === 'creating' || detail.status === 'released' || detail.status === 'deleting'}
              >
                <Icon name="power" size={14} /> {detail.status === 'creating' ? '创建中不可释放' : detail.status === 'released' ? '已释放' : '释放（停算力）'}
              </button>
              <button
                type="button"
                className="btn btn-danger"
                onClick={() => setConfirmPurge(true)}
                disabled={busy || detail.status !== 'released'}
              >
                <Icon name="trash" size={14} /> 真删除（不可逆）
              </button>
            </div>
            <p className="muted">
              release 会 Scale 0 但保留对象和 PVC；purge 只有 released 状态可用，会删除 PVC 与所属 Secret。
            </p>
            {confirmPurge ? (
              <DialogConfirmPurge
                detail={detail}
                busy={busy}
                onConfirm={() => void onPurge()}
                onCancel={() => setConfirmPurge(false)}
              />
            ) : null}
          </section>

          <LogsSection id={id} />
        </>
      )}
    </div>
  );
}

function DialogConfirmPurge({
  detail,
  busy,
  onConfirm,
  onCancel,
}: {
  detail: Schemas['ContainerDetail'];
  busy: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  return (
    <div className="confirm-box">
      <div className="confirm-title">确认永久删除「{detail.name}」？</div>
      <div className="muted">
        将删除 Deployment、Service、ConfigMap、PVC×3 和容器 Secret，不可逆；历史 sessions 和审计记录会保留。
      </div>
      <div className="row mt">
        <button type="button" className="btn btn-danger" onClick={onConfirm} disabled={busy}>
          <Icon name={busy ? 'refresh' : 'trash'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '执行中…' : '确认永久删除'}
        </button>
        <button type="button" className="btn" onClick={onCancel} disabled={busy}><Icon name="x" size={14} /> 取消</button>
      </div>
    </div>
  );
}

function LogsSection({ id }: { id: string }) {
  const [tailText, setTailText] = useState('200');
  const [logs, setLogs] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const loadInFlight = useRef(false);

  async function loadLogs() {
    if (loadInFlight.current) return;
    const tail = Number(tailText);
    if (!Number.isInteger(tail) || tail < 1 || tail > 10000) {
      setError(new Error('tail 必须是 1 到 10000 之间的整数。'));
      return;
    }
    loadInFlight.current = true;
    setBusy(true);
    setError(null);
    try {
      const text = await withNetworkGuard(() => getContainerLogs(id, tail));
      setLogs(text);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      loadInFlight.current = false;
    }
  }

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>容器日志</h3>
          <span className="muted">当前显示最近一段日志；本期不建立长连接 follow。</span>
        </div>
      </div>
      <form
        className="inline-form"
        onSubmit={(event) => {
          event.preventDefault();
          void loadLogs();
        }}
      >
        <label htmlFor="log-tail" className="muted">tail 行数</label>
        <input
          id="log-tail"
          name="tail"
          type="number"
          min={1}
          max={10000}
          value={tailText}
          onChange={(e) => setTailText(e.target.value)}
          className="input-number"
          required
        />
        <button type="submit" className="btn btn-small" disabled={busy}>
          {busy ? '拉取中…' : logs === null ? '拉取日志' : '刷新日志'}
        </button>
        <span className="muted">1–10000</span>
      </form>
      <ErrorBanner error={error} />
      {logs !== null ? <pre className="logs">{logs === '' ? '（空日志）' : logs}</pre> : <p className="muted">尚未拉取。</p>}
    </section>
  );
}
