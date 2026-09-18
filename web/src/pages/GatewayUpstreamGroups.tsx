// 预置上游组自助管理（#156）：列表 + 新建 + 编辑（改名 或 改值，二选一）+ 删除 + 切换。
//
// 三条纪律（对应 #156 的操作模型）：
//   - 建组默认「只存不切换」——切换是全局动作（影响所有 framework 的 worker），必须显式勾选；
//   - 「编辑」一个弹窗两种保存路径，二选一：改了别名 → 只改名（值字段禁用，改名不改值）；
//     没改别名 → 只改值（整体替换，需重填 key——接口不回显明文）；
//   - 列表按站点分隔（同一 baseURL 的多个套餐排在一起），行内以 key 指纹区分：
//     中转站场景 baseURL 恒定、套餐差别只在 key，指纹是唯一可辨依据。
import { Fragment, useCallback, useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { ApiError, withNetworkGuard } from '../api/client';
import {
  activateGatewayUpstream,
  deleteGatewayUpstreamGroup,
  gatewayUpstreams,
  putGatewayUpstreamGroup,
  renameGatewayUpstream,
} from '../api/endpoints';
import { Dialog, ErrorBanner, Field, Icon, Loading } from '../ui';

type Group = Schemas['GatewayUpstreamGroup'];
type UpstreamsView = Schemas['GatewayUpstreamsView'];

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
}: {
  config: Schemas['GatewayConfigView'] | null;
  /** 切换成功后把新的脱敏配置视图交回页面（与上游编辑卡共用同一份）。 */
  onConfigChanged: (next: Schemas['GatewayConfigView']) => void;
}) {
  const [view, setView] = useState<UpstreamsView | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  const [notice, setNotice] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<Group | null>(null);
  const [deleting, setDeleting] = useState<Group | null>(null);
  const [switching, setSwitching] = useState<Group | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    setLoadError(null);
    try {
      setView(await withNetworkGuard(() => gatewayUpstreams()));
    } catch (err) {
      setLoadError(err);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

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

  async function onSwitch(group: Group) {
    await run(async () => {
      const next = await withNetworkGuard(() => activateGatewayUpstream(group.alias));
      onConfigChanged(next);
      setSwitching(null);
      setNotice(`已切到预置组「${group.alias}」（generation ${next.generation}）；下一次请求起生效`);
      await load();
    });
  }

  async function onCreate(alias: string, baseURL: string, apiKey: string, alsoSwitch: boolean) {
    await run(async () => {
      const created = await withNetworkGuard(() => putGatewayUpstreamGroup(alias, { baseURL, apiKey }));
      if (alsoSwitch) {
        const next = await withNetworkGuard(() => activateGatewayUpstream(alias));
        onConfigChanged(next);
      }
      setCreating(false);
      setNotice(`已保存预置组「${created.alias}」（指纹 ${created.keyFingerprint}）${alsoSwitch ? '，并已切换' : '；未切换，需要时点「切换到此组」'}`);
      await load();
    });
  }

  async function onEditSave(group: Group, alias: string, baseURL: string, apiKey: string) {
    await run(async () => {
      if (alias !== group.alias) {
        const res = await withNetworkGuard(() => renameGatewayUpstream(group.alias, { newAlias: alias }));
        setEditing(null);
        const failed = res.failed.length > 0 ? `；${res.failed.length} 个 profile 重绑失败（${res.failed.map((f) => f.profileId).join(', ')}），请在 catalog 页手工改绑` : '';
        setNotice(`已改名为「${res.group.alias}」，重绑 ${res.rebound.length} 个 profile${failed}`);
      } else {
        const saved = await withNetworkGuard(() => putGatewayUpstreamGroup(group.alias, { baseURL, apiKey }));
        setEditing(null);
        setNotice(`已更新组「${saved.alias}」的凭据（指纹 ${saved.keyFingerprint}）；当前生效上游不受影响`);
      }
      await load();
    });
  }

  async function onDelete(group: Group) {
    await run(async () => {
      const res = await withNetworkGuard(() => deleteGatewayUpstreamGroup(group.alias));
      setDeleting(null);
      setNotice(res.existed ? `已删除组「${res.alias}」；运行中的上游不受影响` : `组「${res.alias}」此前已不存在`);
      await load();
    });
  }

  const groups = view?.groups ?? [];
  const activeAlias = view?.activeAlias ?? null;
  const activeFingerprint = config?.apiKey.fingerprint ?? null;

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
        「切换到此组」是全局动作——影响所有 framework 的 worker，下一次请求起生效，不自动回滚；建组与改凭据不动当前生效上游。
      </div>
      {view === null && loading ? <Loading label="正在读取预置组…" /> : null}
      <ErrorBanner error={loadError} />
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
                        {group.alias === activeAlias ? <span className="alias-hit" title="该组就是当前生效的预置上游组">生效中</span> : <span className="muted">非生效组</span>}
                      </td>
                      <td className="table-actions">
                        <button
                          type="button"
                          className="btn btn-small"
                          onClick={() => {
                            setNotice(null);
                            setError(null);
                            setSwitching(group);
                          }}
                          disabled={group.alias === activeAlias || busy}
                        >
                          <Icon name="power" size={14} /> {group.alias === activeAlias ? '当前生效' : '切换到此组'}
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
      {view !== null && activeAlias === null ? (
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
          busy={busy}
          error={error}
          onCancel={() => setCreating(false)}
          onSubmit={(alias, baseURL, apiKey, alsoSwitch) => void onCreate(alias, baseURL, apiKey, alsoSwitch)}
        />
      ) : null}
      {editing !== null ? (
        <GroupForm
          title={`编辑预置组「${editing.alias}」`}
          initialAlias={editing.alias}
          initialBaseURL={editing.baseURL}
          mode="edit"
          busy={busy}
          error={error}
          onCancel={() => setEditing(null)}
          onSubmit={(alias, baseURL, apiKey) => void onEditSave(editing, alias, baseURL, apiKey)}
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
            {deleting.alias === activeAlias ? (
              <div className="banner banner-warn" role="note">
                这是当前生效组的源：删除后「生效中」标记消失（生效槽的值仍在，但不再匹配任何组）。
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
        <Dialog title={`确认切到预置组「${switching.alias}」？`} onDismiss={() => setSwitching(null)} dismissDisabled={busy}>
          <div className="stack">
            <div className="field-grid">
              <Field label="当前生效">
                <span className="mono">{config !== null ? config.upstreamBaseURL : '读取中…'}</span>
              </Field>
              <Field label="切换为">
                <span className="mono">{switching.baseURL}</span>
              </Field>
              <Field label="key 指纹">
                <span className="mono">
                  {activeFingerprint ?? '—'} → {switching.keyFingerprint}
                </span>
              </Field>
              <Field label="生效方式">下一次请求起（Secret watch 热生效）</Field>
            </div>
            <div className="banner banner-warn" role="note">
              全局动作——影响所有 framework 的 worker；<strong>不自动回滚</strong>，如需回退请切回原组。
            </div>
            <ErrorBanner error={error} />
            <div className="row">
              <button type="button" className="btn btn-primary" onClick={() => void onSwitch(switching)} disabled={busy}>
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

/** 新建 / 编辑共用的表单弹窗：编辑时「改了别名 = 只改名（值字段禁用）」，否则「只改值」。 */
function GroupForm({
  title,
  initialAlias,
  initialBaseURL,
  mode,
  busy,
  error,
  onCancel,
  onSubmit,
}: {
  title: string;
  initialAlias: string;
  initialBaseURL: string;
  mode: 'create' | 'edit';
  busy: boolean;
  error: unknown;
  onCancel: () => void;
  onSubmit: (alias: string, baseURL: string, apiKey: string, alsoSwitch: boolean) => void;
}) {
  const [alias, setAlias] = useState(initialAlias);
  const [baseURL, setBaseURL] = useState(initialBaseURL);
  const [apiKey, setApiKey] = useState('');
  const [alsoSwitch, setAlsoSwitch] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const renaming = mode === 'edit' && alias.trim() !== initialAlias;
  const aliasValid = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(alias.trim());

  function submit() {
    if (!aliasValid) {
      setFormError('别名须匹配 ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$（小写字母/数字/中划线，≤63）。');
      return;
    }
    if (renaming) {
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
        {renaming ? (
          <div className="banner banner-info" role="note">
            改名不改值：保存只换键名，并自动把引用旧名的 catalog profile 重绑到新名字。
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
          <label className="row">
            <input type="checkbox" checked={alsoSwitch} onChange={(e) => setAlsoSwitch(e.target.checked)} /> 创建后同时切换到此组（全局动作，影响所有 worker）
          </label>
        ) : null}
        {formError !== null ? (
          <div className="banner banner-error" role="alert">
            {formError}
          </div>
        ) : null}
        {isConflict(error) ? (
          <div className="banner banner-error" role="alert">
            取值与已有组冲突（同 baseURL + 同 key 的两组会让「生效中」判定歧义）：{(error as ApiError).message}
          </div>
        ) : (
          <ErrorBanner error={error} />
        )}
        <div className="row">
          <button type="button" className="btn btn-primary" onClick={submit} disabled={busy}>
            <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '保存中…' : renaming ? '保存（改名）' : '保存'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}
