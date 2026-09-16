import { useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { withNetworkGuard } from '../api/client';
import { getContainer, getContainerLogs, purgeContainer, releaseContainer } from '../api/endpoints';
import { ErrorBanner, Field, InfoBanner, Loading, StatusBadge } from '../ui';

/** 202 受理类操作（release / purge）的统一展示规则（#137）：
 * 只显示"已受理"，不显示"已完成"；受理后立即手动刷新一次详情——
 * release 后 released 状态可见、purge 后 deleting 墓碑可见。不自动轮询。 */
type Accepted = { action: string; note?: string };

export default function ContainerDetail({ id }: { id: string }) {
  const [detail, setDetail] = useState<Schemas['ContainerDetail'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [accepted, setAccepted] = useState<Accepted | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [confirmPurge, setConfirmPurge] = useState(false);
  const inFlight = useRef(false);

  async function refresh() {
    if (inFlight.current) return;
    inFlight.current = true;
    setLoading(true);
    setError(null);
    try {
      const d = await withNetworkGuard(() => getContainer(id));
      setDetail(d);
    } catch (err) {
      setError(err);
      setDetail(null);
    } finally {
      setLoading(false);
      inFlight.current = false;
    }
  }

  useEffect(() => {
    void refresh();
  }, [id]);

  async function onRelease() {
    if (busy) return;
    setBusy(true);
    setError(null);
    setAccepted(null);
    try {
      await withNetworkGuard(() => releaseContainer(id));
      setAccepted({ action: 'release 已受理（202）', note: '副本将缩到 0（停算力），刷新后状态转为 released。' });
      await refresh(); // 受理后立即刷新一次：released 可见
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  async function onPurge() {
    if (busy) return;
    setBusy(true);
    setError(null);
    setAccepted(null);
    try {
      // 二段确认：query confirm 必须等于 containerId；缺失时后端 400 CONFIRM_REQUIRED 指引先 release
      await withNetworkGuard(() => purgeContainer(id));
      setConfirmPurge(false);
      setAccepted({
        action: 'purge 已受理',
        note: '物理删除 Deployment/Service/ConfigMap/PVC×3 与 Secret（不可逆），刷新后可见 deleting 终态墓碑。',
      });
      await refresh(); // 受理后立即刷新一次：deleting 墓碑可见
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="page">
      <div className="page-head">
        <h2>容器详情</h2>
        <button type="button" className="btn" onClick={() => void refresh()}>
          刷新
        </button>
      </div>
      <ErrorBanner error={error} />
      {accepted !== null ? (
        <InfoBanner title={accepted.action}>
          {accepted.note ? <div>{accepted.note}</div> : null}
          <div className="banner-meta">异步操作无完成信号源，不自动轮询——以手动刷新结果为准。</div>
        </InfoBanner>
      ) : null}

      {loading && detail === null ? (
        <Loading />
      ) : detail !== null ? (
        <>
          <section className="card">
            <h3>概览</h3>
            <div className="field-grid">
              <Field label="名称">{detail.name}</Field>
              <Field label="ID">
                <span className="mono">{detail.id}</span>
              </Field>
              <Field label="框架">{detail.framework}</Field>
              <Field label="状态">
                <StatusBadge value={detail.status} />
              </Field>
              <Field label="失败原因">{detail.failureReason ?? '—'}</Field>
              <Field label="期望配置 revision">{detail.version}</Field>
              {detail.runtime ? (
                <>
                  <Field label="IPC 通道">
                    <StatusBadge value={detail.runtime.state} />（{detail.runtime.transport}）
                  </Field>
                  <Field label="runtime 版本">{detail.runtime.runtimeVersion ?? '—'}</Field>
                  <Field label="最近心跳">{detail.runtime.lastHeartbeatAt ?? '—'}</Field>
                  <Field label="最近失败分类">{detail.runtime.lastErrorClass ?? '—'}</Field>
                </>
              ) : null}
              {detail.activitySnapshot ? (
                <>
                  <Field label="活跃 turn 数">
                    {detail.activitySnapshot.turns ?? 'unknown'}
                  </Field>
                  <Field label="通道状态">
                    <StatusBadge value={detail.activitySnapshot.channelState} />
                  </Field>
                </>
              ) : null}
            </div>
          </section>

          <section className="card">
            <h3>操作</h3>
            <div className="row">
              <button type="button" className="btn" onClick={() => void onRelease()} disabled={busy}>
                释放（release，Scale 0 停算力保对象）
              </button>
              <button
                type="button"
                className="btn btn-danger"
                onClick={() => setConfirmPurge(true)}
                disabled={busy}
              >
                真删除（purge，不可逆）
              </button>
            </div>
            <p className="muted">
              purge 前置条件为 released（先释放停算力，再确认删除）；释放后 session start 会自动唤醒。
            </p>
            {confirmPurge ? (
              <div className="confirm-box">
                <div>确认真删除容器 {detail.name}（{detail.id}）？</div>
                <div className="muted">
                  物理删除 Deployment、Service、ConfigMap、PVC×3 与容器所属 Secret，不可逆；历史 sessions
                  保留（行转为 deleting 终态墓碑）。
                </div>
                <div className="row mt">
                  <button type="button" className="btn btn-danger" onClick={() => void onPurge()} disabled={busy}>
                    {busy ? '执行中…' : '确认删除'}
                  </button>
                  <button type="button" className="btn" onClick={() => setConfirmPurge(false)} disabled={busy}>
                    取消
                  </button>
                </div>
              </div>
            ) : null}
          </section>

          <LogsSection id={id} />
        </>
      ) : null}
    </div>
  );
}

function LogsSection({ id }: { id: string }) {
  const [tail, setTail] = useState(200);
  const [logs, setLogs] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  // logs 纪律：text/plain 用 text() 解析；仅 tail 拉取 + 手动刷新（follow 流式不进本期）
  async function loadLogs() {
    if (busy) return;
    const t = Math.min(10000, Math.max(1, Math.trunc(tail)));
    setBusy(true);
    setError(null);
    try {
      const text = await withNetworkGuard(() => getContainerLogs(id, t));
      setLogs(text);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <h3>日志</h3>
      <div className="row">
        <label className="muted">tail 行数（1–10000）</label>
        <input
          type="number"
          min={1}
          max={10000}
          value={tail}
          onChange={(e) => setTail(Number(e.target.value))}
          className="input-number"
        />
        <button type="button" className="btn" onClick={() => void loadLogs()} disabled={busy}>
          {busy ? '拉取中…' : logs === null ? '拉取日志' : '刷新日志'}
        </button>
      </div>
      <ErrorBanner error={error} />
      {logs !== null ? (
        <pre className="logs">{logs === '' ? '（空日志）' : logs}</pre>
      ) : (
        <p className="muted">尚未拉取。</p>
      )}
    </section>
  );
}
