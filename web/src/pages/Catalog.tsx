import { useCallback, useEffect, useRef, useState } from 'react';
import type { Schemas } from '../api/client';
import { isRecord, withNetworkGuard } from '../api/client';
import {
  activateProfile,
  createProfile,
  deleteProfile,
  listAllContainers,
  listProfiles,
  listUpstreamModels,
  updateProfile,
} from '../api/endpoints';
import { Dialog, EmptyState, ErrorBanner, InfoBanner, Loading, statusLabel } from '../ui';

type CatalogProfile = Schemas['CatalogProfile'];

export default function Catalog() {
  const [profiles, setProfiles] = useState<CatalogProfile[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  // 编辑/创建对话框：mode=null 关闭；create 无 profile；edit 带 profile
  const [editing, setEditing] = useState<{ mode: 'create' } | { mode: 'edit'; profile: CatalogProfile } | null>(null);
  const [deleting, setDeleting] = useState<CatalogProfile | null>(null);
  const [activating, setActivating] = useState<CatalogProfile | null>(null);
  const inFlight = useRef(false);

  const refresh = useCallback(async () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setRefreshing(true);
    setError(null);
    try {
      const res = await withNetworkGuard(() => listProfiles());
      setProfiles(res.items);
    } catch (err) {
      setError(err);
    } finally {
      setLoading(false);
      setRefreshing(false);
      inFlight.current = false;
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <p className="eyebrow">模型目录</p>
          <h2>Catalog Profiles</h2>
          <p className="muted">管理可复用的模型目录，并将目录受理到运行中的容器。</p>
        </div>
        <div className="row">
          <button type="button" className="btn" onClick={() => void refresh()} disabled={refreshing}>
            {refreshing ? '刷新中…' : '刷新'}
          </button>
          <button type="button" className="btn btn-primary" onClick={() => setEditing({ mode: 'create' })}>
            新建 profile
          </button>
        </div>
      </div>
      <ErrorBanner error={error} />
      {notice !== null ? <InfoBanner title={notice} /> : null}
      {loading && profiles.length === 0 ? (
        <Loading />
      ) : profiles.length === 0 ? (
        <EmptyState>
          <strong>{error === null ? '暂无 profile' : '暂时无法读取 profile'}</strong>
          <span>{error === null ? '可以先新建一个模型目录。' : '请检查控制面连接后重试。'}</span>
          {error !== null ? <button type="button" className="btn btn-small" onClick={() => void refresh()} disabled={refreshing}>重试</button> : null}
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th>ID</th>
                <th>框架</th>
                <th>名称</th>
                <th>更新时间</th>
                <th>模型条目</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {profiles.map((p) => (
                <tr key={p.id}>
                  <td className="mono">{p.id}</td>
                  <td>{p.framework}</td>
                  <td>{p.name}</td>
                  <td>{p.updatedAt}</td>
                  <td>{entryCount(p)}</td>
                  <td className="row">
                    <button type="button" className="btn btn-small" onClick={() => setEditing({ mode: 'edit', profile: p })}>
                      查看 / 编辑
                    </button>
                    <button type="button" className="btn btn-small" onClick={() => setActivating(p)}>
                      激活到容器
                    </button>
                    <button type="button" className="btn btn-small btn-danger" onClick={() => setDeleting(p)}>
                      删除
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {editing !== null ? (
        <ProfileFormDialog
          editing={editing}
          onDone={(message) => {
            setEditing(null);
            setNotice(message);
            void refresh();
          }}
          onCancel={() => setEditing(null)}
        />
      ) : null}
      {deleting !== null ? (
        <DeleteProfileDialog
          profile={deleting}
          onDone={(message) => {
            setDeleting(null);
            setNotice(message);
            void refresh();
          }}
          onCancel={() => setDeleting(null)}
        />
      ) : null}
      {activating !== null ? (
        <ActivateDialog profile={activating} onCancel={() => setActivating(null)} />
      ) : null}

      <UpstreamModels />
    </div>
  );
}

/** codex 框架 data 为 entries 容器；其它框架为任意对象。 */
function entryCount(p: CatalogProfile): number | string {
  if (p.data && typeof p.data === 'object' && 'entries' in p.data && Array.isArray(p.data.entries)) {
    return p.data.entries.length;
  }
  return '—';
}

// ---- 创建 / 编辑对话框 ----

function ProfileFormDialog({
  editing,
  onDone,
  onCancel,
}: {
  editing: { mode: 'create' } | { mode: 'edit'; profile: CatalogProfile };
  onDone: (message: string) => void;
  onCancel: () => void;
}) {
  const isEdit = editing.mode === 'edit';
  const [id, setId] = useState(isEdit ? editing.profile.id : '');
  const [framework, setFramework] = useState(isEdit ? editing.profile.framework : 'codex');
  const [name, setName] = useState(isEdit ? editing.profile.name : '');
  // 创建默认模板：codex 四字段 entries（契约 minItems 1——空 entries 会被服务端 422 拒绝）
  const [dataText, setDataText] = useState(
    isEdit
      ? JSON.stringify(editing.profile.data, null, 2)
      : JSON.stringify(
          {
            entries: [
              {
                displayName: 'deepseek-v4-flash',
                model: 'deepseek/deepseek-v4-flash',
                contextWindow: 400000,
                reasoningLevels: ['low', 'medium', 'high', 'xhigh'],
                defaultReasoning: 'medium',
              },
            ],
          },
          null,
          2,
        ),
  );
  const [error, setError] = useState<unknown>(null);
  const [parseError, setParseError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const saveInFlight = useRef(false);

  // data 纪律（#137）：raw JSON textarea——前端 JSON.parse 错误本地可见（不发请求），
  // 服务端校验 400/422 经 ErrorBanner 可见；不做结构化表单。
  async function onSave() {
    if (saveInFlight.current) return;
    setParseError(null);
    setError(null);
    const cleanId = id.trim();
    const cleanFramework = framework.trim();
    const cleanName = name.trim();
    if (cleanId === '' || cleanFramework === '' || cleanName === '') {
      setParseError('ID、框架和名称都不能为空。');
      return;
    }
    let data: Record<string, unknown>;
    try {
      const parsed: unknown = JSON.parse(dataText);
      if (!isRecord(parsed)) {
        setParseError('data 必须是 JSON 对象（如 {"entries": [...]}）');
        return;
      }
      data = parsed;
    } catch (err) {
      setParseError(`JSON 解析失败：${err instanceof Error ? err.message : String(err)}`);
      return;
    }
    saveInFlight.current = true;
    setBusy(true);
    try {
      if (isEdit) {
        // 编辑：id 只读不可改；组装 CatalogProfileUpdateRequest（无 id 字段）
        await withNetworkGuard(() =>
          updateProfile(editing.profile.id, { framework: cleanFramework, name: cleanName, data }),
        );
      } else {
        await withNetworkGuard(() => createProfile({ id: cleanId, framework: cleanFramework, name: cleanName, data }));
      }
      onDone(isEdit ? 'profile 已更新' : 'profile 已创建');
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      saveInFlight.current = false;
    }
  }

  return (
    <Dialog title={isEdit ? `编辑 profile · ${editing.profile.id}` : '新建 profile'} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <label className="field-label">
          ID{isEdit ? '（只读，不可修改）' : ''}
          <input
            className="mono"
            value={id}
            onChange={(e) => setId(e.target.value)}
            disabled={isEdit}
            placeholder="如 gpt-5.2-codex"
          />
        </label>
        <label className="field-label" htmlFor="profile-framework">
          框架
          <input
            id="profile-framework"
            list="framework-options"
            value={framework}
            onChange={(e) => setFramework(e.target.value)}
            placeholder="codex / pi / opencode"
          />
          <datalist id="framework-options">
            <option value="codex" />
            <option value="pi" />
            <option value="opencode" />
          </datalist>
        </label>
        <label className="field-label">
          名称
          <input value={name} onChange={(e) => setName(e.target.value)} placeholder="展示名" />
        </label>
        <label className="field-label">
          data（raw JSON）
          <span className="muted">示例来自当前 baseline；保存前请确认模型 slug 和上游名单一致。</span>
          <textarea
            className="mono textarea"
            value={dataText}
            onChange={(e) => setDataText(e.target.value)}
            rows={12}
            spellCheck={false}
          />
        </label>
        {parseError !== null ? (
          <div className="banner banner-error" role="alert">
            {parseError}
          </div>
        ) : null}
        <ErrorBanner error={error} />
        <div className="row">
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void onSave()}
            disabled={busy || id.trim() === '' || framework.trim() === '' || name.trim() === ''}
          >
            {busy ? '保存中…' : '保存'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}

// ---- 删除对话框（二段确认）----

function DeleteProfileDialog({
  profile,
  onDone,
  onCancel,
}: {
  profile: CatalogProfile;
  onDone: (message: string) => void;
  onCancel: () => void;
}) {
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const deleteInFlight = useRef(false);

  async function onDelete() {
    if (deleteInFlight.current) return;
    deleteInFlight.current = true;
    setBusy(true);
    setError(null);
    try {
      // 204 成功；被容器引用时 409（契约：引用时拒绝删除）——ErrorBanner 呈现后端 message
      await withNetworkGuard(() => deleteProfile(profile.id));
      onDone('profile 已删除');
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      deleteInFlight.current = false;
    }
  }

  return (
    <Dialog title={`删除 profile · ${profile.id}`} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <div>确认删除 profile「{profile.name}」（{profile.id}）？</div>
        <p className="muted">被容器引用时后端将拒绝删除（409）。</p>
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-danger" onClick={() => void onDelete()} disabled={busy}>
            {busy ? '删除中…' : '确认删除'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}

// ---- 激活对话框（202 受理制）----

function ActivateDialog({ profile, onCancel }: { profile: CatalogProfile; onCancel: () => void }) {
  const [containers, setContainers] = useState<Schemas['ContainerSummary'][] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [accepted, setAccepted] = useState<string | null>(null);
  const [selected, setSelected] = useState('');
  const [busy, setBusy] = useState(false);
  const activateInFlight = useRef(false);
  const loadContainersInFlight = useRef(false);
  const [loading, setLoading] = useState(true);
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

  async function onActivate() {
    if (activateInFlight.current || selected === '') return;
    activateInFlight.current = true;
    setBusy(true);
    setError(null);
    try {
      // 202 受理制：受理校验通过即返回，链体后台执行（DB 期望态 → ConfigMap → pod 重建）
      await withNetworkGuard(() => activateProfile(selected, profile.id));
      setAccepted(selected);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      activateInFlight.current = false;
    }
  }

  return (
    <Dialog title={`激活 profile · ${profile.id}`} onDismiss={onCancel} dismissDisabled={busy}>
      {accepted !== null ? (
        <div className="stack">
          {/* 展示纪律（#137）：无"已生效"回读源（契约边界）——只显示处理中（已受理），不自动轮询 */}
          <InfoBanner title="激活已受理（202），处理中">
            <div>容器 {accepted} 的 catalog 下发链体在后台执行（可能触发一次 pod 重建，重建窗口内服务短暂中断）。</div>
            <div className="banner-meta">
              激活无"已生效"回读源——最终生效以容器实际行为为准，可在容器详情页手动刷新确认运行状态。
            </div>
          </InfoBanner>
          <div className="row">
            <button type="button" className="btn" onClick={onCancel}>
              关闭
            </button>
          </div>
        </div>
      ) : (
        <div className="stack">
          <p className="muted">
            把「{profile.name}」（{profile.id}）下发到目标容器。
          </p>
          <label className="field-label">
            目标容器
            {containers === null && loading ? (
              <Loading label="容器列表加载中…" />
            ) : containers === null ? (
              <div className="stack">
                <span className="muted">容器列表读取失败。</span>
                <button type="button" className="btn btn-small" onClick={() => void loadContainers()} disabled={loading}>重试</button>
              </div>
            ) : (
              <select value={selected} onChange={(e) => setSelected(e.target.value)}>
                <option value="">— 选择容器 —</option>
                {containers.map((c) => {
                  const statusAvailable = c.status === 'running';
                  const frameworkAvailable = c.framework === profile.framework;
                  const available = statusAvailable && frameworkAvailable;
                  const reason = !statusAvailable
                    ? `${statusLabel(c.status)}，不可用`
                    : !frameworkAvailable
                      ? `框架 ${c.framework} 不匹配`
                      : statusLabel(c.status);
                  return (
                    <option key={c.id} value={c.id} disabled={!available}>
                      {c.name}（{c.id}，{reason}）
                    </option>
                  );
                })}
              </select>
            )}
          </label>
          {containers !== null && !containers.some((c) => c.status === 'running' && c.framework === profile.framework) ? (
            <p className="muted">当前没有与 profile 框架匹配的运行中容器，只有 running 且框架为 {profile.framework} 的容器可以激活。</p>
          ) : null}
          <ErrorBanner error={error} />
          <div className="row">
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void onActivate()}
              disabled={busy || selected === ''}
            >
              {busy ? '提交中…' : '激活'}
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

// ---- 当前上游模型名单（只读）----

function UpstreamModels() {
  const [models, setModels] = useState<Schemas['UpstreamModelList'] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  const load = useCallback(async () => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError(null);
    try {
      const res = await withNetworkGuard(() => listUpstreamModels());
      setModels(res);
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <section className="card">
      <h3>当前上游模型名单</h3>
      <p className="muted">
        控制面代理拉取网关当前上游的 /v1/models（与网关页的「Gateway 当前可用模型」是两个不同名单）。
      </p>
      {models === null && busy ? <Loading label="正在读取上游模型名单…" /> : null}
      {models === null && !busy ? (
        <div className="row">
          <button type="button" className="btn" onClick={() => void load()} disabled={busy}>
            拉取名单
          </button>
        </div>
      ) : null}
      {models !== null ? (
        <>
          <div className="row">
            <button type="button" className="btn" onClick={() => void load()} disabled={busy}>
              {busy ? '刷新中…' : '刷新'}
            </button>
          </div>
          {models.models.length === 0 ? (
            <p className="muted">（空名单）</p>
          ) : (
            <ul className="list">
              {models.models.map((m) => (
                <li key={m.id} className="mono">
                  {m.id}
                </li>
              ))}
            </ul>
          )}
        </>
      ) : null}
      <ErrorBanner error={error} />
    </section>
  );
}
