// 预置上游组自助管理（#156）：列表 + 新建 + 编辑（改名 或 改值，二选一）+ 删除 + 切换。
//
// 三条纪律（对应 #156 的操作模型）：
//   - 建组默认「只存不切换」——切换是全局动作（影响所有 framework 的 worker），必须显式勾选；
//   - 「编辑」一个弹窗两种保存路径，二选一：改了别名 → 只改名（值字段禁用，改名不改值）；
//     没改别名 → 只改值（整体替换，需重填 key——接口不回显明文）；
//   - 列表按站点分隔（同一 baseURL 的多个套餐排在一起），行内以 key 指纹区分：
//     中转站场景 baseURL 恒定、套餐差别只在 key，指纹是唯一可辨依据。
import { Fragment, useCallback, useEffect, useRef, useState } from 'react';
import type { GatewayProtocol, Schemas } from '../api/client';
import { ApiError, withNetworkGuard } from '../api/client';
import {
  activateGatewayProtocolUpstream,
  activateGatewayUpstream,
  deleteGatewayUpstreamGroup,
  gatewayProtocolConfig,
  gatewayProtocolUpstreams,
  gatewayUpstreams,
  listProfiles,
  putGatewayUpstreamGroup,
  renameGatewayUpstream,
} from '../api/endpoints';
import { Dialog, ErrorBanner, Field, Icon, Loading } from '../ui';

type Group = Schemas['GatewayUpstreamGroup'];
type UpstreamsView = Schemas['GatewayUpstreamsView'];
type ConfigView = Schemas['GatewayConfigView'];

// ADR 0021：三个协议各一个生效槽；预置组是全局别名，可分别设为各协议的默认项。
// responses 槽沿用旧端点（同时服务 Codex worker）；chat / messages 走按协议端点。
const PROTOCOLS: GatewayProtocol[] = ['responses', 'chat', 'messages'];
const RESPONSES_WARNING = '会同时影响 Codex worker';

/** 站点分组：同一 baseURL 出现多组时才插站点分隔行（非中转站场景保持朴素一行一组）。 */
function siteRows(groups: Group[]): Array<{ site: string | null; group: Group }> {
  const counts = new Map<string, number>();
  for (const g of groups) counts.set(g.baseURL, (counts.get(g.baseURL) ?? 0) + 1);
  const sorted = [...groups].sort((a, b) => (a.baseURL === b.baseURL ? a.alias.localeCompare(b.alias) : a.baseURL.localeCompare(b.baseURL)));
  const rows: Array<{ site: string | null; group: Group }> = [];
  let lastSite: string | null = null;
  for (const group of sorted) {
    const multi = (counts.get(group.baseURL) ?? 0) > 1;
    if (multi && group.baseURL !== lastSite) {
      rows.push({ site: group.baseURL, group });
    } else {
      rows.push({ site: null, group });
    }
    lastSite = group.baseURL;
  }
  return rows;
}

export function UpstreamGroupsCard({
  config,
  onConfigChanged,
  onConfigRefresh,
}: {
  config: Schemas['GatewayConfigView'] | null;
  /** 切换成功后把新的脱敏配置视图交回页面（与上游编辑卡共用同一份）。 */
  onConfigChanged: (next: Schemas['GatewayConfigView']) => void;
  /** 组操作（建/改/删/改名）后重读页面级 config：生效槽指纹与「生效中」判定都要跟着动（#158）。 */
  onConfigRefresh: () => void;
}) {
  const [view, setView] = useState<UpstreamsView | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  // chat / messages 槽视图与生效组（responses 用页面级 config 与 /v1/gateway/upstreams）；
  // 旧网关无按协议端点时 slotsError 非空。
  const [slots, setSlots] = useState<Partial<Record<GatewayProtocol, { config: ConfigView; activeAlias: string | null }>>>({});
  const [slotsError, setSlotsError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<Group | null>(null);
  const [deleting, setDeleting] = useState<Group | null>(null);
  const [switching, setSwitching] = useState<{ group: Group; protocol: GatewayProtocol } | null>(null);
  // 改名弹窗先列「引用旧名的 profile 数量」（#156 验收）：改名只换键名、引用由 CP 重绑，
  // 数量先摆出来，避免盲改；null = 读取中，failed = 读不到（不阻塞保存）。
  const [refCount, setRefCount] = useState<number | null>(null);
  const [refCountFailed, setRefCountFailed] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    setSlotsError(null);
    try {
      setView(await withNetworkGuard(() => gatewayUpstreams()));
    } catch (err) {
      setLoadError(err);
    }
    try {
      const loadSlot = async (p: GatewayProtocol) => {
        const [config, upstreams] = await Promise.all([
          withNetworkGuard(() => gatewayProtocolConfig(p)),
          withNetworkGuard(() => gatewayProtocolUpstreams(p)),
        ]);
        return { config, activeAlias: upstreams.activeAlias };
      };
      const [chat, messages] = await Promise.all([loadSlot('chat'), loadSlot('messages')]);
      setSlots({ chat, messages });
    } catch (err) {
      setSlotsError(err);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  // 生效槽 generation 变化（外部改上游：上游配置卡保存等）→ 「生效中」是按值判定，槽一变
  // 就必须重算，否则组卡停留在旧标记、要手动刷页面（#162）。首次取到不算变化（同
  // ModelsCard 的纪律），避免冷启动多发一次；组卡自身的操作也会带来一次 generation 变化
  // → 这里多拉一次（一次小 GET），换掉一条「自己操作时要记得同步 ref」的隐式约定。
  const seenGenerationRef = useRef<number | null>(null);
  useEffect(() => {
    const generation = config?.generation ?? null;
    if (generation === null) return;
    if (seenGenerationRef.current === null) {
      seenGenerationRef.current = generation;
      return;
    }
    if (seenGenerationRef.current !== generation) {
      seenGenerationRef.current = generation;
      void load();
    }
  }, [config?.generation, load]);

  // 打开「编辑」时数一遍引用该别名的 profile（改名保存后会由 CP 重绑到新名）。
  useEffect(() => {
    if (editing === null) {
      setRefCount(null);
      setRefCountFailed(false);
      return;
    }
    let cancelled = false;
    setRefCount(null);
    setRefCountFailed(false);
    void (async () => {
      try {
        const res = await withNetworkGuard(() => listProfiles());
        if (!cancelled) setRefCount(res.items.filter((p) => (p.upstreamAlias ?? '') === editing.alias).length);
      } catch {
        if (!cancelled) setRefCountFailed(true);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [editing]);

  async function run(action: () => Promise<void>) {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      await action();
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  async function onSwitch(group: Group, protocol: GatewayProtocol) {
    await run(async () => {
      const next = await withNetworkGuard(() =>
        protocol === 'responses' ? activateGatewayUpstream(group.alias) : activateGatewayProtocolUpstream(protocol, group.alias),
      );
      if (protocol === 'responses') onConfigChanged(next);
      setSwitching(null);
      setNotice(`已确认保存并把预置组「${group.alias}」设为 ${protocol} 的默认项（generation ${next.generation}）；本次配置已确认写入 Secret，并在处理本次请求的网关实例完成生效`);
      await load();
      onConfigRefresh();
    });
  }

  async function activateAfterSave(alias: string) {
    try {
      return await withNetworkGuard(() => activateGatewayUpstream(alias));
    } catch (err) {
      setNotice('第一步保存组已成功；第二步激活未确认成功。组已保存，生效配置可能已变更，请刷新核验，不要自动重试。');
      throw err;
    }
  }

  async function onCreate(alias: string, baseURL: string, apiKey: string, alsoSwitch: boolean, replaced: Group | null) {
    await run(async () => {
      const created = await withNetworkGuard(() => putGatewayUpstreamGroup(alias, { baseURL, apiKey }));
      if (alsoSwitch) {
        setNotice('第一步：预置组已保存；第二步激活进行中，若失败则组仍已保存，请刷新核验。');
        const next = await activateAfterSave(alias);
        onConfigChanged(next);
      }
      setCreating(false);
      const head = replaced !== null
        ? `已覆盖组「${created.alias}」的凭据（指纹 ${replaced.keyFingerprint} → ${created.keyFingerprint}）`
        : `已保存预置组「${created.alias}」（指纹 ${created.keyFingerprint}）`;
      setNotice(`${head}${alsoSwitch ? '，并已切换到该组' : '；未切换，需要时点「切换到此组」'}`);
      await load();
      onConfigRefresh();
    });
  }

  async function onEditSave(group: Group, alias: string, baseURL: string, apiKey: string, alsoSwitch: boolean) {
    await run(async () => {
      if (alias !== group.alias) {
        const res = await withNetworkGuard(() => renameGatewayUpstream(group.alias, { newAlias: alias }));
        setEditing(null);
        const failed = res.failed.length > 0 ? `；${res.failed.length} 个 profile 重绑失败（${res.failed.map((f) => f.profileId).join(', ')}），请在 catalog 页手工改绑` : '';
        setNotice(`已改名为「${res.group.alias}」，重绑 ${res.rebound.length} 个 profile${failed}`);
      } else {
        const saved = await withNetworkGuard(() => putGatewayUpstreamGroup(group.alias, { baseURL, apiKey }));
        if (alsoSwitch) {
          setNotice('第一步：组凭据已保存；第二步激活进行中，若失败则组仍已保存，请刷新核验。');
          const next = await activateAfterSave(saved.alias);
          onConfigChanged(next);
          setNotice(`已更新组「${saved.alias}」的凭据（指纹 ${group.keyFingerprint} → ${saved.keyFingerprint}）并已切换到新凭据（generation ${next.generation}）；本次配置已确认写入 Secret，并在处理本次请求的网关实例完成生效`);
        } else {
          setNotice(`已更新组「${saved.alias}」的凭据（指纹 ${group.keyFingerprint} → ${saved.keyFingerprint}）；生效槽仍是旧值，需点「切换到此组」才会生效`);
        }
      }
      setEditing(null);
      await load();
      onConfigRefresh();
    });
  }

  async function onDelete(group: Group) {
    await run(async () => {
      const res = await withNetworkGuard(() => deleteGatewayUpstreamGroup(group.alias));
      setDeleting(null);
      setNotice(res.existed ? `已删除组「${res.alias}」；运行中的上游不受影响（生效槽持有的是值的拷贝）` : `组「${res.alias}」此前已不存在`);
      await load();
      onConfigRefresh();
    });
  }

  const groups = view?.groups ?? [];
  const activeAlias = view?.activeAlias ?? null;
  const activeFingerprint = config?.apiKey.fingerprint ?? null;
  const actives: Record<GatewayProtocol, string | null> = {
    responses: activeAlias,
    chat: slots.chat?.activeAlias ?? null,
    messages: slots.messages?.activeAlias ?? null,
  };
  const slotViews: Record<GatewayProtocol, ConfigView | null> = {
    responses: config,
    chat: slots.chat?.config ?? null,
    messages: slots.messages?.config ?? null,
  };

  return (
    <section className="card">
      <div className="section-head">
        <div>
          <h3>预置上游组</h3>
          <span className="muted">每组给 baseURL 与 key 指纹；凭据明文只在网关 Secret</span>
        </div>
        <div className="row">
          <button
            type="button"
            className="btn btn-small"
            onClick={() => {
              setNotice(null);
              setError(null);
              setCreating(true);
            }}
            disabled={busy}
          >
            <Icon name="plus" size={14} /> 新建预置组
          </button>
          <button type="button" className="btn btn-small" onClick={() => void load()} disabled={loading}>
            <Icon name="refresh" size={14} className={loading ? 'spin' : undefined} /> {loading ? '读取中…' : '刷新'}
          </button>
        </div>
      </div>
      <div className="banner banner-warn" role="note">
        「设为默认」是全局动作——修改该协议的共享生效槽（responses 槽{RESPONSES_WARNING}）；成功只确认处理请求的网关实例已生效，不自动回滚；建组与改凭据不动当前生效上游。
      </div>
      <div className="table-scroll">
        <table className="table">
          <thead>
            <tr>
              <th>协议</th>
              <th>baseURL</th>
              <th>key 指纹</th>
              <th>默认组</th>
            </tr>
          </thead>
          <tbody>
            {PROTOCOLS.map((p) => {
              const slot = slotViews[p];
              return (
                <tr key={p}>
                  <td className="mono strong">{p}</td>
                  <td className="mono">{slot === null ? '—' : slot.apiKey.configured ? slot.upstreamBaseURL : <span className="muted">未配置</span>}</td>
                  <td className="mono muted">{slot?.apiKey.fingerprint ?? '—'}</td>
                  <td className="mono">{actives[p] ?? <span className="muted">无匹配组</span>}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      {view === null && loading ? <Loading label="正在读取预置组…" /> : null}
      <ErrorBanner error={loadError} />
      {isCapabilityUnsupported(slotsError) ? (
        <div className="banner banner-info" role="status">
          网关尚未升级到支持按协议生效槽的版本：chat / messages 暂不可用，responses 不受影响。
        </div>
      ) : (
        <ErrorBanner error={slotsError} />
      )}
      {view !== null ? (
        groups.length === 0 ? (
          <p className="muted">还没有预置组。用「新建预置组」存一组（需要别名 + baseURL + key）。</p>
        ) : (
          <div className="table-scroll">
            <table className="table">
              <thead>
                <tr>
                  <th>别名</th>
                  <th>key 指纹</th>
                  <th>状态</th>
                  <th aria-label="操作" />
                </tr>
              </thead>
              <tbody>
                {siteRows(groups).map(({ site, group }) => (
                  <Fragment key={group.alias}>
                    {site !== null ? (
                      <tr className="site-row">
                        <td colSpan={4}>
                          <span className="mono">{site}</span> <span className="muted">（同站点的多组靠 key 指纹区分）</span>
                        </td>
                      </tr>
                    ) : null}
                    <tr>
                      <td className="mono strong">{group.alias}</td>
                      <td className="mono muted" title={group.baseURL}>
                        {group.keyFingerprint}
                      </td>
                      <td>
                        {PROTOCOLS.some((p) => actives[p] === group.alias) ? (
                          <span className="alias-hit" title="该组是这些协议当前的默认项">
                            默认：{PROTOCOLS.filter((p) => actives[p] === group.alias).join(' / ')}
                          </span>
                        ) : (
                          <span className="muted">非默认组</span>
                        )}
                      </td>
                      <td className="table-actions">
                        <button
                          type="button"
                          className="btn btn-small"
                          onClick={() => {
                            setNotice(null);
                            setError(null);
                            setSwitching({ group, protocol: PROTOCOLS.find((p) => actives[p] !== group.alias) ?? 'responses' });
                          }}
                          disabled={PROTOCOLS.every((p) => actives[p] === group.alias) || busy}
                        >
                          <Icon name="power" size={14} /> 设为默认…
                        </button>
                        <button
                          type="button"
                          className="btn btn-small"
                          onClick={() => {
                            setNotice(null);
                            setError(null);
                            setEditing(group);
                          }}
                          disabled={busy}
                        >
                          <Icon name="edit" size={14} /> 编辑
                        </button>
                        <button
                          type="button"
                          className="btn btn-small"
                          onClick={() => {
                            setNotice(null);
                            setError(null);
                            setDeleting(group);
                          }}
                          disabled={busy}
                        >
                          <Icon name="trash" size={14} /> 删除
                        </button>
                      </td>
                    </tr>
                  </Fragment>
                ))}
              </tbody>
            </table>
          </div>
        )
      ) : null}
      {view !== null && groups.length > 0 && activeAlias === null ? (
        <p className="muted">
          当前生效槽与任何组都不同（手工切换态）：生效 key 指纹 {activeFingerprint ?? '—'}。可用「切换上游」改回某组的值，或直接切到上面任一组。
        </p>
      ) : null}
      {notice !== null ? (
        <div className="banner banner-info" role="status">
          {notice}
        </div>
      ) : null}
      <ErrorBanner error={error} />

      {creating ? (
        <GroupForm
          title="新建预置组"
          initialAlias=""
          initialBaseURL=""
          mode="create"
          existingGroups={groups}
          activeProtocols={[]}
          busy={busy}
          error={error}
          onCancel={() => setCreating(false)}
          onSubmit={(alias, baseURL, apiKey, alsoSwitch) => {
            const replaced = groups.find((g) => g.alias === alias) ?? null;
            void onCreate(alias, baseURL, apiKey, alsoSwitch, replaced);
          }}
        />
      ) : null}
      {editing !== null ? (
        <GroupForm
          title={`编辑预置组「${editing.alias}」`}
          initialAlias={editing.alias}
          initialBaseURL={editing.baseURL}
          mode="edit"
          existingGroups={groups}
          activeProtocols={PROTOCOLS.filter((p) => actives[p] === editing.alias)}
          refCount={refCount}
          refCountFailed={refCountFailed}
          busy={busy}
          error={error}
          onCancel={() => setEditing(null)}
          onSubmit={(alias, baseURL, apiKey, alsoSwitch) => void onEditSave(editing, alias, baseURL, apiKey, alsoSwitch)}
        />
      ) : null}
      {deleting !== null ? (
        <Dialog title={`删除预置组「${deleting.alias}」？`} onDismiss={() => setDeleting(null)} dismissDisabled={busy}>
          <div className="stack">
            <div className="field-grid">
              <Field label="别名">
                <span className="mono">{deleting.alias}</span>
              </Field>
              <Field label="站点">
                <span className="mono">{deleting.baseURL}</span>
              </Field>
              <Field label="key 指纹">
                <span className="mono">{deleting.keyFingerprint}</span>
              </Field>
              <Field label="影响">
                <span>删除这组凭据；<strong>当前生效上游不受影响</strong>（生效槽持有的是值的拷贝）</span>
              </Field>
            </div>
            {PROTOCOLS.some((p) => actives[p] === deleting.alias) ? (
              <div className="banner banner-warn" role="note">
                这是协议默认组的源：删除后默认标记消失（各生效槽的值仍在，但不再匹配任何组）。
              </div>
            ) : null}
            {isConflict(error) ? (
              <div className="banner banner-error" role="alert">
                仍有 catalog profile 引用该组：{(error as ApiError).message}。请先到 catalog 页把 profile 改绑到别的组再删。
              </div>
            ) : (
              <ErrorBanner error={error} />
            )}
            <div className="row">
              <button type="button" className="btn btn-primary" onClick={() => void onDelete(deleting)} disabled={busy}>
                <Icon name={busy ? 'refresh' : 'trash'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '删除中…' : '确认删除'}
              </button>
              <button type="button" className="btn" onClick={() => setDeleting(null)} disabled={busy}>
                取消
              </button>
            </div>
          </div>
        </Dialog>
      ) : null}
      {switching !== null ? (
        <Dialog title={`确认把预置组「${switching.group.alias}」设为默认？`} onDismiss={() => setSwitching(null)} dismissDisabled={busy}>
          <div className="stack">
            <div className="row">
              {PROTOCOLS.map((p) => (
                <label key={p} className="confirm-check">
                  <input
                    type="radio"
                    name="switch-protocol"
                    checked={switching.protocol === p}
                    disabled={busy || actives[p] === switching.group.alias}
                    onChange={() => setSwitching({ ...switching, protocol: p })}
                  />{' '}
                  {p}
                </label>
              ))}
            </div>
            <div className="field-grid">
              <Field label="当前生效">
                <span className="mono">{slotViews[switching.protocol]?.upstreamBaseURL || '未配置'}</span>
              </Field>
              <Field label="切换为">
                <span className="mono">{switching.group.baseURL}</span>
              </Field>
              <Field label="key 指纹">
                <span className="mono">
                  {slotViews[switching.protocol]?.apiKey.fingerprint ?? '—'} → {switching.group.keyFingerprint}
                </span>
              </Field>
              <Field label="生效方式">确认 Secret 写入后在处理请求的实例生效</Field>
            </div>
            {switching.protocol === 'responses' ? (
              <div className="banner banner-warn" role="note">
                responses 槽{RESPONSES_WARNING}：Codex 的全部请求都改用这组凭据。
              </div>
            ) : null}
            <div className="banner banner-warn" role="note">
              共享配置修改，仅确认处理请求的网关实例生效；<strong>不自动回滚</strong>，如需回退请切回原组。
            </div>
            <ErrorBanner error={error} />
            <div className="row">
              <button type="button" className="btn btn-primary" onClick={() => void onSwitch(switching.group, switching.protocol)} disabled={busy}>
                <Icon name={busy ? 'refresh' : 'power'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '切换中…' : '确认切换'}
              </button>
              <button type="button" className="btn" onClick={() => setSwitching(null)} disabled={busy}>
                取消
              </button>
            </div>
          </div>
        </Dialog>
      ) : null}
    </section>
  );
}

function isConflict(err: unknown): boolean {
  return err instanceof ApiError && err.status === 409;
}

/** 新 CP + 旧网关的升级窗口：按协议端点不存在是预期状态，不是故障。 */
function isCapabilityUnsupported(err: unknown): boolean {
  return err instanceof ApiError && err.code === 'GATEWAY_CAPABILITY_UNSUPPORTED';
}

/** 新建 / 编辑共用的表单弹窗。
 *
 *  三条"别让人猜"的纪律（#158 live 反馈）：
 *   - 新建时别名已存在 → **不静默覆盖**：默认拦下并给出「编辑该组 / 换名」两条出路，
 *     想覆盖必须勾选确认（文案里摊开被覆盖组的现状指纹 → 新值指纹）；
 *   - 编辑"当前生效组"改值 → 生效槽持的是旧值的拷贝（ADR 0011 决策 5），所以默认勾选
 *     「保存后同时切换」并显式说明；取消勾选时提示词会明写"生效槽仍是旧值"；
 *   - 改名态禁改值（改名不改值），两条保存路径二选一。 */
function GroupForm({
  title,
  initialAlias,
  initialBaseURL,
  mode,
  existingGroups,
  activeProtocols,
  refCount = null,
  refCountFailed = false,
  busy,
  error,
  onCancel,
  onSubmit,
}: {
  title: string;
  initialAlias: string;
  initialBaseURL: string;
  mode: 'create' | 'edit';
  existingGroups: Group[];
  /** 编辑对象当前是哪些协议槽的默认组（保存只改组，不更新这些生效槽）。 */
  activeProtocols: GatewayProtocol[];
  /** 引用该别名的 catalog profile 数量（改名弹窗先列引用者；null = 读取中）。 */
  refCount?: number | null;
  refCountFailed?: boolean;
  busy: boolean;
  error: unknown;
  onCancel: () => void;
  onSubmit: (alias: string, baseURL: string, apiKey: string, alsoSwitch: boolean) => void;
}) {
  const [alias, setAlias] = useState(initialAlias);
  const [baseURL, setBaseURL] = useState(initialBaseURL);
  const [apiKey, setApiKey] = useState('');
  const switchesResponses = mode === 'edit' && activeProtocols.includes('responses');
  const [alsoSwitch, setAlsoSwitch] = useState(switchesResponses);
  const [overwriteAck, setOverwriteAck] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const renaming = mode === 'edit' && alias.trim() !== initialAlias;
  const aliasValid = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(alias.trim());
  // 同名组（新建时）：不静默覆盖，必须先显式确认
  const duplicated = mode === 'create' ? existingGroups.find((g) => g.alias === alias.trim()) ?? null : null;

  function submit() {
    if (!aliasValid) {
      setFormError('别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$（小写字母/数字/中划线，≤63）。');
      return;
    }
    if (duplicated !== null && !overwriteAck) {
      setFormError('该名字已存在。要改它的凭据请用「编辑」；确实要覆盖请勾选下方确认。');
      return;
    }
    if (renaming) {
      // 改名撞名不会覆盖对方（网关侧 409），在这里先拦下：少一次必失败的往返，文案也更直白。
      if (existingGroups.some((g) => g.alias === alias.trim())) {
        setFormError(`名字「${alias.trim()}」已被另一组占用。改名不会覆盖它——请换个名字，或先处理那一组。`);
        return;
      }
      setFormError(null);
      onSubmit(alias.trim(), initialBaseURL, '', false);
      return;
    }
    if (baseURL.trim() === '') {
      setFormError('baseURL 必填。');
      return;
    }
    if (apiKey.trim() === '') {
      setFormError('key 必填且需重填（接口不回显明文；整体替换不是字段级合并）。');
      return;
    }
    setFormError(null);
    onSubmit(alias.trim(), baseURL.trim(), apiKey.trim(), alsoSwitch);
  }

  return (
    <Dialog title={title} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <label className="field-label">
          别名
          <input className="mono" value={alias} onChange={(e) => setAlias(e.target.value)} placeholder="如 tg-pro / corp" autoComplete="off" spellCheck={false} />
        </label>
        {duplicated !== null ? (
          <div className="banner banner-warn" role="note">
            <strong>该名字已存在</strong>：组「{duplicated.alias}」（{duplicated.baseURL}，指纹 {duplicated.keyFingerprint}）。要改它的凭据请关掉本弹窗用「编辑」；要新建请换个名字。
            <label className="confirm-check">
              <input type="checkbox" checked={overwriteAck} onChange={(e) => setOverwriteAck(e.target.checked)} /> 我确认<strong>覆盖</strong>组「{duplicated.alias}」的凭据（指纹 {duplicated.keyFingerprint} → 新值）
            </label>
          </div>
        ) : null}
        {renaming ? (
          <div className="banner banner-info" role="note">
            改名不改值：保存只换键名，并自动把引用旧名的 catalog profile 重绑到新名字
            {refCountFailed
              ? '（引用数读取失败，不影响保存）'
              : refCount === null
                ? '（引用数读取中…）'
                : `（当前被 ${refCount} 个 profile 引用）`}
            。
          </div>
        ) : null}
        {mode === 'edit' && !renaming && activeProtocols.length > 0 ? (
          <div className="banner banner-warn" role="note">
            这是 <strong>{activeProtocols.join(' / ')}</strong> 的默认组：生效槽持有的是旧值的拷贝，保存只改组，不会更新这些生效槽，运行中的上游仍是旧凭据。
            {activeProtocols.some((p) => p !== 'responses')
              ? ` ${activeProtocols.filter((p) => p !== 'responses').join(' / ')} 需要保存后在列表里逐个「设为默认…」重新激活。`
              : null}
            {switchesResponses ? (
              <label className="confirm-check">
                <input type="checkbox" checked={alsoSwitch} onChange={(e) => setAlsoSwitch(e.target.checked)} /> 保存后同时切换 responses 槽（{RESPONSES_WARNING}；确认写入 Secret 并在处理请求的网关实例生效）
              </label>
            ) : null}
          </div>
        ) : null}
        <label className="field-label">
          上游 baseURL
          <input
            className="mono"
            value={baseURL}
            onChange={(e) => setBaseURL(e.target.value)}
            placeholder="http://<节点IP>:3000（仅 origin，不含路径 / 查询）"
            disabled={renaming}
            autoComplete="off"
            spellCheck={false}
          />
        </label>
        <label className="field-label">
          API key（{mode === 'create' ? '必填' : renaming ? '改名时不改值' : '必填，只写不回显'}）
          <input
            type="password"
            value={apiKey}
            onChange={(e) => setApiKey(e.target.value)}
            placeholder="只写不回显；保存后仅显示脱敏指纹"
            disabled={renaming}
            autoComplete="new-password"
          />
        </label>
        {mode === 'create' ? (
          <label className="confirm-check">
            <input type="checkbox" checked={alsoSwitch} onChange={(e) => setAlsoSwitch(e.target.checked)} /> 创建后同时设为 responses 默认项（{RESPONSES_WARNING}；共享配置修改，仅确认处理请求的网关实例生效）
          </label>
        ) : null}
        {formError !== null ? (
          <div className="banner banner-error" role="alert">
            {formError}
          </div>
        ) : null}
        {isConflict(error) ? (
          <div className="banner banner-error" role="alert">
            与已有组冲突（同 baseURL + 同 key 的两组会让「生效中」判定歧义；改名撞名也会冲突）：{(error as ApiError).message}
          </div>
        ) : (
          <ErrorBanner error={error} />
        )}
        <div className="row">
          <button type="button" className="btn btn-primary" onClick={submit} disabled={busy}>
            <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '保存中…' : renaming ? '保存（改名）' : duplicated !== null ? '覆盖保存' : '保存'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}
