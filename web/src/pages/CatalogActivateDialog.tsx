// 激活对话框（#144 v1 自 Catalog.tsx 拆出——主文件已超 1000 行）。
// framework 硬校验保留（既有：非 running / 框架不匹配的容器禁用）；新增模型
// 存在性软校验：拉当前全局上游名单比对 profile 的 entries[].model。软校验是
// 事实校验而非声明式绑定——不命中只警告 + 确认兜底，绝不阻断；名单拉取失败
// （404/502/504）时明示「无法校验、已跳过」（fail-open）。
// 当前上游由列表页 props 传入（单一来源；弹窗不再自取一份，否则同屏两个结论）。
import { useCallback, useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { isRecord, withNetworkGuard } from '../api/client';
import { activateProfile, getCatalogActivationStatus, listAllContainers, listUpstreamModels } from '../api/endpoints';
import { Dialog, ErrorBanner, Icon, InfoBanner, Loading, SelectMenu, statusLabel } from '../ui';
import { entriesOf } from '../catalog';

type CatalogProfile = Schemas['CatalogProfile'];

/** New verification evidence must not be inferred from historical activation modes. */
function ActivationOutcome({ status }: { status: Schemas['CatalogActivationStatus'] }) {
  if (status.status === 'failed') {
    return (
      <div className="banner banner-warn" role="alert">
        <div className="banner-title">激活失败</div>
        <div>未确认生效：{status.failedReason ?? '未知原因（见审计 container.catalog.failed）'}。配置可能已下发或进程已重启；Pod 保留、不自动回滚或重建。修正后可显式重试，任务不会自动续跑。</div>
      </div>
    );
  }
  if (status.verification !== 'paseo-model-list') {
    return (
      <InfoBanner title="历史激活记录">
        <div>模式：{status.mode ?? '未知'}；此记录没有 Paseo 模型目录可见性证据，不能据此确认当前目录生效。新激活不会自动重建 Pod。</div>
      </InfoBanner>
    );
  }
  return (
    <InfoBanner title="已确认：Paseo 模型目录可见">
      <div>文件 hash 匹配、Paseo 重启命令完成，且通过 Paseo 确认期望模型可见。Pod 未重建；不代表中断的任务已续跑。</div>
    </InfoBanner>
  );
}

/** profile 声明的请求模型列表（软校验对象）：取 data.entries[].model（形状见 ../catalog.ts，
 *  任何含该容器的 framework 都比对——data 是任意 JSON，非 codex 也可能保留同形数据）；
 *  无条目 / 全为空 → null（不适用，跳过校验）。 */
function profileModelSlugs(profile: CatalogProfile): string[] | null {
  const entries = entriesOf(profile.data);
  if (entries === null) return null;
  const slugs = entries
    .map((entry) => (isRecord(entry) && typeof entry.model === 'string' ? entry.model.trim() : ''))
    .filter((slug) => slug !== '');
  return slugs.length > 0 ? slugs : null;
}

type ModelCheck =
  | { kind: 'loading' }
  | { kind: 'ok'; unmatched: string[] }
  | { kind: 'unavailable'; error: unknown };

export function ActivateDialog({
  profile,
  upstream,
  upstreamFailed,
  activeAlias,
  onCancel,
}: {
  profile: CatalogProfile;
  /** 当前全局上游 baseURL（列表页已取，单一来源）；null = 尚未取到。 */
  upstream: string | null;
  /** 列表页读取当前上游失败——展示「读取失败」，不阻断激活。 */
  upstreamFailed: boolean;
  /** 当前生效的预置上游组（#146）；null = 无匹配组或读取失败。 */
  activeAlias: string | null;
  onCancel: () => void;
}) {
  const [containers, setContainers] = useState<Schemas['ContainerSummary'][] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [accepted, setAccepted] = useState<string | null>(null);
  // 生效结果回读（#174）：受理后轮询至终态（activated/failed）；终态缺失的
  // 极端情况（审计写失败）由超时兜底提示，不代表链体失败。
  const [finalStatus, setFinalStatus] = useState<Schemas['CatalogActivationStatus'] | null>(null);
  const [pollTimedOut, setPollTimedOut] = useState(false);
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(true);
  const [modelCheck, setModelCheck] = useState<ModelCheck | null>(null);
  // 软校验基准（#146）：profile 有绑定就按绑定组取名单（那才是它运行时要用的上游），
  // 未绑定才回落当前全局上游。
  const boundAlias = profile.upstreamAlias ?? null;
  const [riskConfirmed, setRiskConfirmed] = useState(false);
  const activateInFlight = useRef(false);
  const loadContainersInFlight = useRef(false);

  const loadContainers = useCallback(async () => {
    if (loadContainersInFlight.current) return;
    loadContainersInFlight.current = true;
    setLoading(true);
    setError(null);
    try {
      setContainers(await withNetworkGuard(() => listAllContainers()));
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
      loadContainersInFlight.current = false;
    }
  }, []);

  useEffect(() => {
    void loadContainers();
  }, [loadContainers]);

  // 生效结果轮询（#174）：2s 间隔回读审计推导状态至终态；4min 兜底超时
  //（文件刷新与模型确认预算约 4min——超时只降级提示）。单次读取失败
  // 不终止轮询（网络抖动容忍）；弹窗关闭即清理，不留后台常驻请求。
  useEffect(() => {
    if (accepted === null || finalStatus !== null) return;
    let cancelled = false;
    const startedAt = Date.now();
    const timer = setInterval(() => {
      if (cancelled) return;
      if (Date.now() - startedAt > 4 * 60_000) {
        clearInterval(timer);
        setPollTimedOut(true);
        return;
      }
      void (async () => {
        try {
          const st = await withNetworkGuard(() => getCatalogActivationStatus(accepted));
          if (cancelled) return;
          if (st.status === 'activated' || st.status === 'failed') {
            clearInterval(timer);
            setFinalStatus(st);
          }
        } catch {
          /* 单次读取失败继续轮询；持续失败由 4min 超时兜底 */
        }
      })();
    }, 2000);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [accepted, finalStatus]);

  // 模型存在性软校验：拉当前上游名单比对；失败 fail-open，不阻断。
  useEffect(() => {
    const slugs = profileModelSlugs(profile);
    if (slugs === null) return;
    setModelCheck({ kind: 'loading' });
    void (async () => {
      try {
        const list = await withNetworkGuard(() => listUpstreamModels(boundAlias ?? undefined));
        const ids = new Set(list.models.map((model) => model.id.trim()));
        setModelCheck({ kind: 'ok', unmatched: slugs.filter((slug) => !ids.has(slug)) });
      } catch (err) {
        setModelCheck({ kind: 'unavailable', error: err });
      }
    })();
  }, [profile, boundAlias]);

  async function onActivate() {
    if (activateInFlight.current || selected === '') return;
    activateInFlight.current = true;
    setBusy(true);
    setError(null);
    try {
      // 202 受理制：受理校验通过即返回，链体后台执行（DB 期望态 → ConfigMap →
      // 仅 Pod 内进程操作，不回退 Pod 重建，#275）
      await withNetworkGuard(() => activateProfile(selected, profile.id));
      setFinalStatus(null);
      setPollTimedOut(false);
      setAccepted(selected);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      activateInFlight.current = false;
    }
  }

  const unmatched = modelCheck?.kind === 'ok' ? modelCheck.unmatched : [];
  const riskGate = unmatched.length > 0 && !riskConfirmed;
  // 校验未回前不放行：否则「未命中警告 + 确认兜底」会在上游最慢时静默失效
  // （恰恰是名单不匹配最可能发生的场景）。名单拉取**失败**不算校验中，仍 fail-open。
  const checkPending = modelCheck?.kind === 'loading';

  return (
    <Dialog title={`激活 profile · ${profile.id}`} onDismiss={onCancel} dismissDisabled={busy} wide>
      {accepted !== null ? (
        <div className="stack">
          {finalStatus !== null ? (
            <ActivationOutcome status={finalStatus} />
          ) : (
            <InfoBanner title="激活已受理（202），正在生效…">
              <div>
                容器 {accepted} 的 catalog 链体在后台执行：等待文件刷新、重启 Paseo、确认模型可见。
                失败或结果未知均保留 Pod，不自动重建。
              </div>
              <div className="banner-meta">
                {pollTimedOut
                  ? '回读超时（4 分钟）——链体可能仍在执行；尚未确认生效，不会自动重建 Pod，结果可稍后在容器详情页刷新确认。'
                  : '每 2 秒回读一次生效状态，终态（成功 / 失败）自动展示。'}
              </div>
            </InfoBanner>
          )}
          <div className="row">
            <button type="button" className="btn" onClick={onCancel}>
              <Icon name="x" size={14} /> 关闭
            </button>
          </div>
        </div>
      ) : (
        <div className="stack">
          <p className="muted">
            把「{profile.name}」（{profile.id}）下发到目标容器。此操作将重启 Paseo 并中断交互（包括电脑端）；正在执行的任务不会自动续跑。Pod 与容器可写层保留，失败或结果未知时不会自动重建。
          </p>
          <p className="muted">
            {boundAlias !== null ? (
              <>
                关联上游组：<span className="mono">{boundAlias}</span>
                {boundAlias === activeAlias ? (
                  <span className="alias-hit" title="该组就是当前生效的预置上游组">生效中</span>
                ) : (
                  <span className="muted">（非当前生效组——激活后需切换上游才可用其模型）</span>
                )}
              </>
            ) : (
              <>
                当前全局上游：
                {upstream !== null ? <span className="mono">{upstream}</span> : upstreamFailed ? '读取失败' : '读取中…'}
              </>
            )}
          </p>
          <label className="field-label">
            目标容器
            {containers === null && loading ? (
              <Loading label="容器列表加载中…" />
            ) : containers === null ? (
              <div className="stack">
                <span className="muted">容器列表读取失败。</span>
                <button type="button" className="btn btn-small" onClick={() => void loadContainers()} disabled={loading}><Icon name="refresh" size={14} /> 重试</button>
              </div>
            ) : (
              <SelectMenu
                ariaLabel="选择目标容器"
                className="activate-container-select"
                value={selected}
                onChange={setSelected}
                placeholder="— 选择容器 —"
                searchable
                searchPlaceholder="搜索容器名称或 ID"
                emptyText="没有匹配的容器"
                options={containers.map((c) => {
                  const statusAvailable = c.status === 'running';
                  const frameworkAvailable = c.framework === 'codex' && profile.framework === 'codex';
                  const available = statusAvailable && frameworkAvailable;
                  const note = !statusAvailable
                    ? statusLabel(c.status)
                    : !frameworkAvailable
                      ? `框架 ${c.framework} 不匹配`
                      : statusLabel(c.status);
                  return {
                    value: c.id,
                    disabled: !available,
                    triggerLabel: `${c.name}（${c.id}）`,
                    searchText: `${c.name} ${c.id} ${c.status}`,
                    label: (
                      <>
                        <span className="select-option-main">{c.name}</span>
                        <span className="select-option-sub mono">{c.id}</span>
                      </>
                    ),
                    note,
                  };
                })}
              />
            )}
          </label>
          {containers !== null && !containers.some((c) => c.status === 'running' && c.framework === 'codex' && profile.framework === 'codex') ? (
            <p className="muted">当前没有可激活的运行中 Codex 容器；catalog 激活仅支持 Codex。</p>
          ) : null}

          {checkPending ? <p className="muted">正在校验模型是否在当前上游名单中…校验完成前不可激活（拉取失败则不阻断）。</p> : null}
          {modelCheck?.kind === 'ok' && unmatched.length === 0 ? (
            <p className="muted">模型校验：全部条目都在当前上游名单中。</p>
          ) : null}
          {modelCheck?.kind === 'ok' && unmatched.length > 0 ? (
            <div className="banner banner-warn" role="alert">
              <div className="banner-title banner-title-icon"><Icon name="alert" size={15} /> {unmatched.length} 个模型未在当前上游名单中</div>
              <div className="mono model-unmatched">{unmatched.join('、')}</div>
              <div className="banner-meta">
                激活会照常受理，但调用这些模型可能失败。名单为精确匹配，存在命名差异误报的可能——确认后可继续。
              </div>
              <label className="confirm-check">
                <input type="checkbox" checked={riskConfirmed} onChange={(e) => setRiskConfirmed(e.target.checked)} />
                我已了解风险，仍然激活
              </label>
            </div>
          ) : null}
          {modelCheck?.kind === 'unavailable' ? (
            <p className="muted">
              无法校验模型名单（{modelCheck.error instanceof Error ? modelCheck.error.message : String(modelCheck.error)}），已跳过；不影响激活。
            </p>
          ) : null}

          <ErrorBanner error={error} />
          <div className="row">
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void onActivate()}
              disabled={busy || selected === '' || riskGate || checkPending}
            >
              <Icon name={busy ? 'refresh' : 'download'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '提交中…' : '激活'}
            </button>
            <button type="button" className="btn" onClick={onCancel} disabled={busy}>
              取消
            </button>
          </div>
        </div>
      )}
    </Dialog>
  );
}
