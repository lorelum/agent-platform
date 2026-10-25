// OMP 配置列表与新建（#321）。配置是 config.yml/models.yml 的内容真源：
// 保存不广播；容器需要显式“应用并重载”。被容器（含 released）引用的配置禁止删除。
import { useCallback, useEffect, useRef, useState } from 'react';
import { ApiError, withNetworkGuard } from '../api/client';
import {
  createOmpConfig,
  deleteOmpConfig,
  listOmpConfigs,
  type OmpConfigProfile,
} from '../api/endpoints';
import { NEW_CONFIG_YAML, NEW_MODELS_YAML } from '../omp/constants';
import { navigate } from '../router';
import { Dialog, EmptyState, ErrorBanner, Icon, InfoBanner, Loading } from '../ui';
import OmpInjectDialog from './OmpInjectDialog';

export default function OmpConfigs() {
  const [items, setItems] = useState<OmpConfigProfile[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState<OmpConfigProfile | null>(null);
  const [injecting, setInjecting] = useState<OmpConfigProfile | null>(null);
  const inFlight = useRef(false);

  const refresh = useCallback(async () => {
    if (inFlight.current) return;
    inFlight.current = true;
    setRefreshing(true);
    setError(null);
    try {
      setItems((await withNetworkGuard(listOmpConfigs)).items);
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
          <h3>OMP</h3>
        </div>
        <div className="row">
          <button type="button" className="btn" onClick={() => void refresh()} disabled={refreshing}>
            <Icon name="refresh" /> {refreshing ? '刷新中…' : '刷新'}
          </button>
          <button type="button" className="btn btn-primary" onClick={() => setCreating(true)}>
            <Icon name="plus" /> 新建配置
          </button>
        </div>
      </div>
      {injecting !== null ? <OmpInjectDialog profile={injecting} onCancel={() => setInjecting(null)} /> : null}
      <ErrorBanner error={error} />
      {notice !== null ? <InfoBanner title={notice} /> : null}
      {loading ? (
        <Loading label="正在读取 OMP 配置…" />
      ) : items.length === 0 ? (
        <EmptyState>
          <strong>{error === null ? '暂无 OMP 配置' : '暂时无法读取 OMP 配置'}</strong>
          <span>
            {error === null
              ? '新建一个配置后，创建或整组更新容器时才能选择 OMP。'
              : '请检查控制面连接后重试。'}
          </span>
          {error !== null ? (
            <button type="button" className="btn btn-small" onClick={() => void refresh()} disabled={refreshing}>
              <Icon name="refresh" size={14} /> 重试
            </button>
          ) : null}
        </EmptyState>
      ) : (
        <div className="table-scroll">
          <table className="table">
            <thead>
              <tr>
                <th>ID</th>
                <th>名称</th>
                <th>版本</th>
                <th>更新时间（UTC）</th>
                <th aria-label="操作" />
              </tr>
            </thead>
            <tbody>
              {items.map((profile) => (
                <tr key={profile.id}>
                  <td className="mono">{profile.id}</td>
                  <td>{profile.name}</td>
                  <td>{profile.version}</td>
                  <td>{profile.updatedAt}</td>
                  <td className="row">
                    <button
                      type="button"
                      className="btn btn-small"
                      onClick={() => navigate(`/agent-config/omp/${encodeURIComponent(profile.id)}`)}
                    >
                      <Icon name="edit" size={14} /> 查看 / 编辑
                    </button>
                    <button type="button" className="btn btn-small" onClick={() => setInjecting(profile)}>
                      <Icon name="download" size={14} /> 注入容器
                    </button>
                    <button
                      type="button"
                      className="btn btn-small btn-danger btn-icon-only"
                      title={`删除配置 ${profile.id}`}
                      aria-label={`删除配置 ${profile.id}`}
                      onClick={() => setDeleting(profile)}
                    >
                      <Icon name="trash" size={14} />
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {creating ? (
        <CreateOmpConfigDialog
          onCancel={() => setCreating(false)}
          onCreated={(profile) => {
            setCreating(false);
            navigate(`/agent-config/omp/${encodeURIComponent(profile.id)}`);
          }}
        />
      ) : null}
      {deleting !== null ? (
        <DeleteOmpConfigDialog
          profile={deleting}
          onCancel={() => setDeleting(null)}
          onDeleted={(message) => {
            setDeleting(null);
            setNotice(message);
            void refresh();
          }}
        />
      ) : null}
    </div>
  );
}

function CreateOmpConfigDialog({
  onCancel,
  onCreated,
}: {
  onCancel: () => void;
  onCreated: (profile: OmpConfigProfile) => void;
}) {
  const [id, setId] = useState('');
  const [name, setName] = useState('');
  const [error, setError] = useState<unknown>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);

  async function onCreate() {
    if (busyRef.current) return;
    setError(null);
    setFormError(null);
    const cleanName = name.trim();
    const cleanId = id.trim();
    if (cleanName === '') {
      setFormError('名称必填。');
      return;
    }
    if (cleanName.length > 256) {
      setFormError('名称最长 256 字符。');
      return;
    }
    if (cleanId !== '' && !/^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$/.test(cleanId)) {
      setFormError('ID 只能用小写字母、数字和连字符，且首尾必须是字母或数字（最长 49）。');
      return;
    }
    busyRef.current = true;
    setBusy(true);
    try {
      const profile = await withNetworkGuard(() =>
        createOmpConfig({
          ...(cleanId === '' ? {} : { id: cleanId }),
          name: cleanName,
          configYAML: NEW_CONFIG_YAML,
          modelsYAML: NEW_MODELS_YAML,
        }),
      );
      onCreated(profile);
    } catch (err) {
      setError(err);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  return (
    <Dialog title="新建 OMP 配置" onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <label className="field-label">
          ID（可选）
          <input
            className="mono"
            value={id}
            onChange={(event) => setId(event.target.value)}
            placeholder="留空由服务端生成，如 omp-3f2a…"
            autoComplete="off"
          />
        </label>
        <label className="field-label">
          名称（必填）
          <input value={name} onChange={(event) => setName(event.target.value)} placeholder="如 统一初始配置" />
        </label>
        {formError !== null ? <div className="banner banner-error" role="alert">{formError}</div> : null}
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-primary" onClick={() => void onCreate()} disabled={busy}>
            <Icon name={busy ? 'refresh' : 'check'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '创建中…' : '创建'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            <Icon name="x" size={14} /> 取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}

function DeleteOmpConfigDialog({
  profile,
  onCancel,
  onDeleted,
}: {
  profile: OmpConfigProfile;
  onCancel: () => void;
  onDeleted: (message: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const inUse = error instanceof ApiError && error.code === 'CONFIG_IN_USE';

  async function onDelete() {
    setBusy(true);
    setError(null);
    try {
      await withNetworkGuard(() => deleteOmpConfig(profile.id));
      onDeleted(`已删除 OMP 配置「${profile.name}」`);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }

  return (
    <Dialog title={`删除 OMP 配置 · ${profile.id}`} onDismiss={onCancel} dismissDisabled={busy}>
      <div className="stack">
        <p>
          删除配置 <strong>{profile.name}</strong>（{profile.id}）不会删除已有容器，也不会改变已应用的实例快照；
          但后续整组更新/应用不能再选择它。
        </p>
        {inUse ? (
          <div className="banner warning" role="alert">
            该配置仍被某个容器（含已释放实例）应用，服务端拒绝删除。请先给这些实例应用其他配置，再重试。
          </div>
        ) : null}
        <ErrorBanner error={error} />
        <div className="row">
          <button type="button" className="btn btn-danger" onClick={() => void onDelete()} disabled={busy}>
            <Icon name={busy ? 'refresh' : 'trash'} size={14} className={busy ? 'spin' : undefined} /> {busy ? '删除中…' : '确认删除'}
          </button>
          <button type="button" className="btn" onClick={onCancel} disabled={busy}>
            <Icon name="x" size={14} /> 取消
          </button>
        </div>
      </div>
    </Dialog>
  );
}
