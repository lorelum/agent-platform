import { useCallback, useEffect, useRef, useState } from 'react';
import { navigate } from '../router';
import type { Schemas } from '../api/client';
import { ApiError, withNetworkGuard } from '../api/client';
import {
  getContainer,
  getContainerConfig,
  getContainerLogs,
  listOmpConfigs,
  purgeContainer,
  releaseContainer,
  restartContainer,
  wakeContainer,
  updateContainerConfig,
  collectResidentFacts,
  updateResidentCombination,
  type OmpConfigProfile,
} from '../api/endpoints';
import { EmptyState, ErrorBanner, Field, Icon, InfoBanner, Loading, SelectMenu, StatusBadge, statusLabel } from '../ui';

type Accepted = { action: string; note: string };

export default function ContainerDetail({ id }: { id: string }) {
  const [detail, setDetail] = useState<Schemas['ContainerDetail'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [accepted, setAccepted] = useState<Accepted | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [confirmPurge, setConfirmPurge] = useState(false);
  const [confirmRestart, setConfirmRestart] = useState(false);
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

  async function onWake() {
    if (busy || detail === null || detail.status !== 'released') return;
    setBusy(true);
    setError(null);
    try {
      const result = await withNetworkGuard(() => wakeContainer(id));
      setAccepted({
        action: result.status === 'running' ? '容器已运行' : '唤醒已受理',
        note: `控制面返回状态：${result.status}。准备仅确认 Kubernetes Ready 与 IPC 注册，不保证原生服务完整健康。可手动刷新查看进展。`,
      });
      await refresh();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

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

  async function onRestart() {
    if (busy || detail === null || detail.status !== 'running') return;
    setBusy(true);
    setError(null);
    try {
      const result = await withNetworkGuard(() => restartContainer(id));
      setConfirmRestart(false);
      setAccepted({
        action: '重启已受理',
        note: `控制面返回状态：${result.status || 'running'}。Pod 滚动重建中，PVC 与对象全保留；生效信号是运行时实例 ID 变化。`,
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
      await withNetworkGuard(() => purgeContainer(id));
      setConfirmPurge(false);
      // 容器行随 purge 删除（ADR 0013）：详情页已无数据可刷新，回列表。
      navigate('/containers');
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
          <div className="detail-head-back">
            <a className="back-link" href="#/containers"><Icon name="arrow-left" size={15} /> 返回容器列表</a>
          </div>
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
            </div>
          </section>

          <ResidentOperations key={id} detail={detail} onChanged={refresh} />


          <section className="card">
            <div className="section-head">
              <h3>生命周期操作</h3>
              <span className="muted">操作完成后可手动刷新确认状态</span>
            </div>
            <div className="row">
              <button
                type="button"
                className="btn"
                onClick={() => void onWake()}
                disabled={busy || detail.status !== 'released'}
              >
                <Icon name="power" size={14} /> {detail.status === 'creating' ? '准备中…' : '唤醒（恢复算力）'}
              </button>
              <button
                type="button"
                className="btn"
                onClick={() => setConfirmRestart(true)}
                disabled={busy || detail.status !== 'running'}
              >
                <Icon name="refresh" size={14} /> 重启（滚动重建）
              </button>
              <button
                type="button"
                className="btn"
                onClick={() => void onRelease()}
                disabled={busy || detail.status === 'creating' || detail.status === 'released' || detail.status === 'deleting'}
              >
                <Icon name="power" size={14} /> {detail.status === 'creating' ? '准备中不可释放' : detail.status === 'released' ? '已释放' : '释放（停算力）'}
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
            {detail.status === 'failed' && detail.failureReason === 'object_missing' ? (
              <div className="banner warning" role="alert">
                <strong>保留资源缺失或身份不符。</strong>
                <span className="muted">
                  系统不会自动重建原生 PVC 或反复重试；请先核对 Kubernetes 对象、PVC、DB refs 与备份，
                  再决定专项恢复或显式 purge。
                </span>
              </div>
            ) : null}
            <p className="muted">
              restart 滚动重建 Pod（PVC 与对象全保留，仅 running 可用）；release 会 Scale 0 但保留对象和
              PVC；wake 显式恢复算力，不创建原生会话；purge 只有 released 状态可用，会删除 PVC 与所属 Secret。
              running 仅表示 Kubernetes Ready 与 IPC 注册，不保证原生服务完整健康。
            </p>
            {confirmRestart ? (
              <div className="confirm-box">
                <div className="confirm-title">确认重启「{detail.name}」？</div>
                <div className="muted">
                  Pod 重建会中断在途会话；PVC 数据与对象保留，但非 PVC 路径中的手装工具和临时配置可能丢失，状态保持 running。
                  （catalog 激活已不走此路径——pod 内进程重启生效，pod 不重建，#174）
                </div>
                <div className="row mt">
                  <button type="button" className="btn" onClick={() => void onRestart()} disabled={busy}>
                    <Icon name={busy ? 'refresh' : 'refresh'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '执行中…' : '确认重启'}
                  </button>
                  <button type="button" className="btn" onClick={() => setConfirmRestart(false)} disabled={busy}><Icon name="x" size={14} /> 取消</button>
                </div>
              </div>
            ) : null}
            {confirmPurge ? (
              <DialogConfirmPurge
                detail={detail}
                busy={busy}
                onConfirm={() => void onPurge()}
                onCancel={() => setConfirmPurge(false)}
              />
            ) : null}
          </section>

          <ExpectedConfigCard id={id} />

          <LogsSection id={id} />
        </>
      )}
    </div>
  );
}

function ResidentOperations({ detail, onChanged }: {
  detail: Schemas['ContainerDetail'];
  onChanged: () => Promise<void>;
}) {
  const [busy, setBusy] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState('');
  const resident = detail.resident;
  const maintenance = resident?.combination === undefined;
  const [ompConfigs, setOmpConfigs] = useState<OmpConfigProfile[] | null>(null);
  const [ompConfigError, setOmpConfigError] = useState<unknown>(null);
  const [ompConfigId, setOmpConfigId] = useState('');
  const pending = useRef<{
    revision: number;
    maintenance: boolean;
    ompConfigId?: string;
    key: string;
  } | null>(null);

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      try {
        const list = await withNetworkGuard(listOmpConfigs);
        if (!cancelled) setOmpConfigs(list.items);
      } catch (err) {
        if (!cancelled) setOmpConfigError(err);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, []);

  async function collect() {
    setBusy(true);
    setError(null);
    try {
      await withNetworkGuard(() => collectResidentFacts(detail.id));
      setNotice('已登记可核实事实。未修改 Pod；仍需显式维护切换。');
      await onChanged();
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  function buildOperation() {
    return {
      revision: detail.version,
      maintenance,
      ...(ompConfigId.trim() === '' ? {} : { ompConfigId }),
      key: crypto.randomUUID(),
    };
  }

  async function update() {
    setBusy(true);
    setError(null);
    const operation = pending.current ?? buildOperation();
    pending.current = operation;
    try {
      await withNetworkGuard(() =>
        updateResidentCombination(
          detail.id,
          {
            revision: operation.revision,
            maintenance: operation.maintenance,
            ...(operation.ompConfigId === undefined ? {} : { ompConfigId: operation.ompConfigId }),
          },
          operation.key,
        ),
      );
      pending.current = null;
      setConfirmed(false);
      setOmpConfigId('');
      setNotice('完整目标已保存；后台按该目标替换，released 保持零副本。失败保留数据与身份，不自动回滚。');
      await onChanged();
    } catch (err) {
      setError(err);
      if (err instanceof ApiError && err.status === 409) {
        pending.current = null;
        await onChanged();
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <div className="section-head"><h3>固定运行组合</h3></div>
      <ErrorBanner error={error} />
      {notice ? <InfoBanner title="操作结果">{notice}</InfoBanner> : null}
      {resident?.combination ? (
        <pre className="mono">{JSON.stringify(resident.combination, null, 2)}</pre>
      ) : (
        <p className="muted">旧实例尚未切换。CP 升级、事实采集及候选登记均不会替换健康旧 Pod。</p>
      )}
      {resident?.legacyFacts ? <p className="mono">原镜像：{resident.legacyFacts.image}；依据：{resident.legacyFacts.evidence}</p> : null}
      <pre className="mono">{JSON.stringify(resident?.volumeClaims ?? {}, null, 2)}</pre>
      <p className="muted">身份 Secret：{resident?.identitySecret ?? '未核实'}。重启、恢复与 release/wake 沿用原组合；仅此操作采用最新完整候选。</p>
      {maintenance ? (
        <>
          <button type="button" className="btn" disabled={busy} onClick={() => void collect()}>采集旧实例事实（不改 Pod）</button>
          <p className="muted">released 或缺少运行证据时，按运行手册通过受鉴权 facts API 补充已核实外部事实；不能用模板冒充历史。</p>
        </>
      ) : null}

      <div className="field-grid">
        <div className="field-label">
          <span>当前运行 agent 集合</span>
          <span className="mono">
            {resident?.combination
              ? Object.keys(resident.combination.agents).join(' + ') || '未核实'
              : '旧实例未切换（维护筛选后才能整组更新）'}
          </span>
          <span className="muted">
            不提供独立增删装开关。首次为 Codex-only 实例选择 OMP 配置时，后端会在本次整组更新中加装 OMP；
            不选择则保留当前 agent 集合与已应用快照。OMP 只能通过整组目标加装，不能在此移除。
          </span>
        </div>
        <label className="field-label">
          OMP 配置（可选）
          {ompConfigs === null && ompConfigError === null ? <Loading label="读取 OMP 配置…" /> : null}
          {ompConfigs !== null ? (
            <SelectMenu
              ariaLabel="整组更新的 OMP 配置"
              value={ompConfigId}
              onChange={setOmpConfigId}
              placeholder={
                detail.omp === undefined
                  ? '— 不选择（保持当前 agent 集合，不加装 OMP） —'
                  : `保持当前快照（${detail.omp.configId}）`
              }
              searchable
              options={[
                detail.omp === undefined
                  ? { value: '', label: '不选择（保持当前 agent 集合，不加装 OMP）' }
                  : { value: '', label: `保持当前快照（${detail.omp.configId}）`, note: `version ${detail.omp.version}` },
                ...ompConfigs.map((profile) => ({
                  value: profile.id,
                  label: `${profile.name}（${profile.id}）`,
                  note: `version ${profile.version}`,
                })),
              ]}
            />
          ) : null}
          {ompConfigError !== null ? <span className="muted">读取 OMP 配置失败；本次仍可执行不改变 OMP 的整组更新。</span> : null}
          <span className="muted">
            选择配置会固定该版内容：Codex-only 实例由此加装 OMP；已有 OMP 实例则替换实例快照。
            整组更新替换 Pod 可能中断在途会话，目标固定为最新完整候选，失败不自动回滚。
          </span>
        </label>
      </div>

      <label className="confirm-check">
        <input type="checkbox" checked={confirmed} disabled={busy} onChange={(event) => setConfirmed(event.target.checked)} />
        我已安排维护窗口，接受中断、运行内容变化及无自动回滚；复用原数据与身份。
      </label>
      <div className="row">
        <button type="button" className="btn btn-danger" onClick={() => void update()}
          disabled={busy || !confirmed || !['running', 'released', 'failed'].includes(detail.status) || (maintenance && !resident?.legacyFacts)}>
          {pending.current ? '重试同一次整组更新' : maintenance ? '显式维护切换到拆分组合' : '更新整组到最新完整候选'}
        </button>
      </div>
    </section>
  );
}


/**
 * 期望配置卡（#154）：`config` 是自由 object（契约 additionalProperties）→ raw JSON
 * 编辑器而非受控表单；提交体必须带 `version`（乐观并发），409 = 版本过期 → 重新拉取。
 * **生效语义**：PUT 只写期望态，不触发生效——codex 的 config/catalog 是 startup-only
 * （需下次激活链；激活以 pod 内进程重启生效、pod 不重建，#174），卡片固定文案
 * 说明，禁止暗示即时生效。
 */
function ExpectedConfigCard({ id }: { id: string }) {
  const [loaded, setLoaded] = useState<Schemas['ContainerConfig'] | null>(null);
  const [text, setText] = useState('');
  const [dirty, setDirty] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  // fetchConfig 只做「拉一次并落状态」，不带重入守卫：保存成功与 409 重拉都必须绕过守卫
  // 直接调用（在 busy 作用域里调 load() 会被守卫静默吞掉——issue #160 的根因）。
  const fetchConfig = useCallback(async () => {
    const next = await withNetworkGuard(() => getContainerConfig(id));
    setLoaded(next);
    setText(next.config === null ? '' : JSON.stringify(next.config, null, 2));
    setDirty(false);
  }, [id]);

  const load = useCallback(async () => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      await fetchConfig();
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }, [fetchConfig]);

  useEffect(() => {
    void load();
  }, [load]);

  async function onSave() {
    if (busyRef.current || loaded === null) return;
    setFormError(null);
    setNotice(null);
    setError(null);
    let parsed: unknown;
    try {
      parsed = JSON.parse(text === '' ? '{}' : text);
    } catch {
      setFormError('config 必须是合法 JSON 对象。');
      return;
    }
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      setFormError('config 必须是 JSON 对象。');
      return;
    }
    busyRef.current = true;
    setBusy(true);
    try {
      const result = await withNetworkGuard(() =>
        updateContainerConfig(id, { version: loaded.version, config: parsed as Record<string, unknown> }),
      );
      setNotice(`已保存期望配置（version ${result.version}）`);
      try {
        await fetchConfig(); // 回读刷新：version 与规范化后的 config 以服务端为准
      } catch (reloadErr) {
        setError(reloadErr); // 保存已成功；回读失败按读取错误呈现（可点「刷新」重试）
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        try {
          await fetchConfig();
          setFormError('配置已被他处更新（版本过期），已重新拉取最新值，请确认后再次保存。');
        } catch (reloadErr) {
          setError(reloadErr);
          setFormError('配置已被他处更新（版本过期）；重新拉取失败，请点「刷新」后再保存。');
        }
      } else {
        setError(err);
      }
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>期望配置</h3>
          <span className="muted">
            当前 revision {loaded !== null ? loaded.version : '—'}（保存须带此版本号，避免覆盖他处更新）
          </span>
        </div>
        <button type="button" className="btn btn-small" onClick={() => void load()} disabled={busy}>
          <Icon name="refresh" size={14} className={busy ? 'spin' : undefined} /> {busy ? '读取中…' : '刷新'}
        </button>
      </div>
      <div className="banner banner-warn" role="note">
        保存只改「期望态」：codex 的配置与 catalog 在容器启动时注入，<strong>需下次激活才在容器内生效</strong>（激活 = pod 内进程重启，pod 与已装工具不丢，#174），不会即时生效。
      </div>
      {loaded === null && busy ? <Loading label="正在读取期望配置…" /> : null}
      {loaded !== null ? (
        <div className="stack">
          <label className="field-label">
            config（JSON；空对象 = 无期望配置）
            <textarea
              className="textarea"
              rows={8}
              value={text}
              onChange={(e) => {
                setText(e.target.value);
                setDirty(true);
                setFormError(null);
              }}
              spellCheck={false}
            />
          </label>
          {formError !== null ? (
            <div className="banner banner-error" role="alert">
              {formError}
            </div>
          ) : null}
          {notice !== null ? (
            <div className="banner banner-info" role="status">
              {notice}
            </div>
          ) : null}
          <div className="row">
            <button type="button" className="btn btn-primary" onClick={() => void onSave()} disabled={busy || !dirty}>
              <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '保存中…' : '保存期望配置'}
            </button>
            <span className="muted">未修改时保存不可用。</span>
          </div>
        </div>
      ) : null}
      <ErrorBanner error={error} />
    </section>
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
        将删除 Deployment、Service、ConfigMap、PVC×3 和容器 Secret，不可逆；容器行与平台关联记录会删除，历史审计记录保留。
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
  // 自动刷新（#154）：30s 轮询，默认关；切路由即卸载（effect 清理）不留后台常驻请求，
  // 页面不可见时跳过本轮（省一次 k8s 日志读取）。tail 上限 10000，默认 200 不拉全量。
  const [auto, setAuto] = useState(false);
  const loadInFlight = useRef(false);
  const tailRef = useRef(tailText);
  tailRef.current = tailText;

  const loadLogs = useCallback(
    async (overrideTail?: string) => {
      if (loadInFlight.current) return;
      const tail = Number(overrideTail ?? tailRef.current);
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
    },
    [id],
  );

  useEffect(() => {
    if (!auto) return undefined;
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'visible') void loadLogs();
    }, 30000);
    return () => window.clearInterval(timer);
  }, [auto, loadLogs]);

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>容器日志</h3>
          <span className="muted">当前显示最近一段日志；本期不建立长连接 follow（后端已支持，前端未接）。</span>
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
        <label className="confirm-check">
          <input type="checkbox" checked={auto} onChange={(e) => setAuto(e.target.checked)} />
          自动刷新（30s）
        </label>
        <span className="muted">1–10000</span>
      </form>
      {auto ? (
        <p className="muted">每 30s 自动拉取一次；离开本页即停止，页面不可见时跳过本轮。</p>
      ) : null}
      <ErrorBanner error={error} />
      {logs !== null ? <pre className="logs">{logs === '' ? '（空日志）' : logs}</pre> : <p className="muted">尚未拉取。</p>}
    </section>
  );
}
