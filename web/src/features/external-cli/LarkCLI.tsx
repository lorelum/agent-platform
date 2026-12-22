import { useState, type ReactNode } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import type { Schemas } from '@/api/client';
import { ActionButton } from '@/components/Button';
import { ErrorBanner, FeedbackBanner, useToast } from '@/components/Feedback';
import { FormField, PasswordInput } from '@/components/Form';
import { Icon } from '@/components/Icon';
import { EmptyState, Field, Loading, SectionCard } from '@/components/Layout';
import { ConfirmDialog, Dialog } from '@/components/Overlay';
import { SelectMenu } from '@/components/SelectMenu';
import { deleteLarkConfig, getWorkerLark, injectWorkerLark, listLarkConfigs, saveLarkConfig } from './lark-api';
import { injectionTargets } from '@/api/containers';
import { LarkAuthorizationDialog } from './LarkAuthorizationDialog';
import { WorkerReferences } from '@/features/resources/WorkerReferences';

const DELIVERY = { succeeded: '已确认', failed: '失败', unknown: '未确认' };

function deliveryBadge(status: 'succeeded' | 'failed' | 'unknown') {
  const tone = status === 'succeeded' ? 'ok' : status === 'failed' ? 'error' : 'warn';
  return (
    <span className={`badge badge-${tone}`}>
      <span className="badge-dot" aria-hidden="true" />
      {DELIVERY[status]}
    </span>
  );
}

export default function LarkCLI({ renderHeader }: { renderHeader: (action: ReactNode) => ReactNode }) {
  const configs = useQuery({ queryKey: ['lark-configs'], queryFn: listLarkConfigs });
  const [editing, setEditing] = useState<Schemas['LarkConfig'] | 'new' | null>(null);
  const [confirmDelete, setConfirmDelete] = useState<Schemas['LarkConfig'] | null>(null);
  const [deleteError, setDeleteError] = useState<unknown>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [injecting, setInjecting] = useState<Schemas['LarkConfig'] | null>(null);
  const [authorizing, setAuthorizing] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [delivery, setDelivery] = useState<Schemas['LarkConfig'] | null>(null);
  const toast = useToast();
  const empty = configs.isSuccess && configs.data.items.length === 0;
  const authorization = configs.data?.items.find((config) => config.id === authorizing);

  async function handleDelete(config: Schemas['LarkConfig']) {
    setDeletingId(config.id);
    setBusy(true);
    setDeleteError(null);
    try {
      await deleteLarkConfig(config.id);
      setConfirmDelete(null);
      await configs.refetch();
      toast.success(`已删除 Lark 配置「${config.name}」`);
    } catch (err) {
      setDeleteError(err);
    } finally {
      setBusy(false);
      setDeletingId(null);
    }
  }

  return (
    <>
      {renderHeader(
        !empty ? (
          <button type="button" className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}>
            <Icon name="plus" size={15} />
            新建 Lark 配置
          </button>
        ) : null,
      )}
      <section className="stack" aria-label="Lark CLI">
        <ErrorBanner error={configs.error} />
        {delivery?.deliveries?.length ? (
          <SectionCard title={`${delivery.name} · 凭据交付结果`} compact>
            <div className="table-wrap" aria-label="Lark 轮换结果">
              <table className="table">
                <thead>
                  <tr>
                    <th>环境</th>
                    <th>配置同步</th>
                    <th>Agent 生效</th>
                  </tr>
                </thead>
                <tbody>
                  {delivery.deliveries.map((item) => (
                    <tr key={item.workerId}>
                      <td>
                        <Link className="mono" to={`/environments/${encodeURIComponent(item.workerId)}`}>
                          {item.workerId}
                        </Link>
                      </td>
                      <td>{deliveryBadge(item.delivery)}</td>
                      <td>{deliveryBadge(item.adoption)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </SectionCard>
        ) : null}
        {configs.isPending ? (
          <Loading />
        ) : empty ? (
          <EmptyState icon="code">
            <h3>暂无 Lark 配置</h3>
            <p>接入飞书或 Lark 开放平台企业自建应用，让常驻环境内的 Agent 可直接调用飞书文档、消息与日历。</p>
            <button type="button" className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}>
              <Icon name="plus" size={15} />
              新建 Lark 配置
            </button>
          </EmptyState>
        ) : configs.data?.items.length ? (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>命名配置</th>
                  <th>应用</th>
                  <th>凭据存储</th>
                  <th>引用环境</th>
                  <th className="col-actions">操作</th>
                </tr>
              </thead>
              <tbody>
                {configs.data.items.map((config) => (
                  <tr key={config.id}>
                    <td>
                      <div style={{ fontWeight: 'var(--weight-medium)' }}>{config.name}</div>
                      <div className="mono muted small">{config.id}</div>
                    </td>
                    <td>
                      <div className="mono">{config.appId}</div>
                      <div className="muted small">{config.brand === 'feishu' ? '飞书' : 'Lark'}</div>
                    </td>
                    <td>
                      <span className={`badge ${config.secretSaved ? 'badge-ok' : 'badge-warn'}`}>
                        <span className="badge-dot" aria-hidden="true" />
                        {config.secretSaved ? 'Secret 已保存' : 'Secret 缺失'}
                      </span>
                    </td>
                    <td>
                      <WorkerReferences workers={config.workers} />
                    </td>
                    <td className="col-actions">
                      <div className="table-actions">
                        <button type="button" className="btn btn-ghost btn-small" disabled={busy} onClick={() => setInjecting(config)}>
                          <Icon name="upload" size={14} />
                          注入
                        </button>
                        <button
                          type="button"
                          className="btn btn-ghost btn-small"
                          disabled={busy || !config.workers.length}
                          title={!config.workers.length ? '请先点击左侧「注入」，将该应用配置到至少一个运行中的环境后再进行用户授权' : undefined}
                          onClick={() => setAuthorizing(config.id)}
                        >
                          <Icon name="external" size={14} />
                          用户授权
                        </button>
                        <button type="button" className="btn btn-ghost btn-small" disabled={busy} onClick={() => setEditing(config)}>
                          <Icon name="edit" size={14} />
                          编辑
                        </button>
                        <ActionButton
                          icon="trash"
                          label="删除"
                          busyLabel="删除中…"
                          ariaLabel={`删除 ${config.name}`}
                          disabled={busy || deletingId !== null || config.workers.length > 0}
                          busy={deletingId === config.id}
                          onClick={() => {
                            setDeleteError(null);
                            setConfirmDelete(config);
                          }}
                        />
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
      </section>
      {editing ? (
        <ConfigDialog
          config={editing}
          onSaved={setDelivery}
          onClose={() => {
            setEditing(null);
            void configs.refetch();
          }}
        />
      ) : null}
      {injecting ? <InjectDialog config={injecting} onClose={() => setInjecting(null)} /> : null}
      {authorization ? <LarkAuthorizationDialog config={authorization} onClose={() => setAuthorizing(null)} /> : null}
      {confirmDelete !== null ? (
        <ConfirmDialog
          title={`删除 Lark 应用配置「${confirmDelete.name}」？`}
          description="删除后该 Lark 应用配置及保存的 App Secret 将被移除，操作不可恢复。"
          tone="danger"
          confirmLabel="确认删除"
          busyLabel="删除中…"
          busy={deletingId === confirmDelete.id}
          error={deleteError}
          onConfirm={() => handleDelete(confirmDelete)}
          onCancel={() => {
            if (deletingId === null) {
              setConfirmDelete(null);
              setDeleteError(null);
            }
          }}
        />
      ) : null}
    </>
  );
}

function ConfigDialog({
  config,
  onClose,
  onSaved,
}: {
  config: Schemas['LarkConfig'] | 'new';
  onClose: () => void;
  onSaved: (saved: Schemas['LarkConfig']) => void;
}) {
  const client = useQueryClient();
  const current = config === 'new' ? undefined : config;
  const [name, setName] = useState(current?.name ?? '');
  const [appId, setAppId] = useState(current?.appId ?? '');
  const [brand, setBrand] = useState<'feishu' | 'lark'>(current?.brand ?? 'feishu');
  const [appSecret, setAppSecret] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const dismiss = () => {
    if (!busy) onClose();
  };
  return (
    <Dialog title={current ? '编辑 Lark 应用配置' : '新建 Lark 应用配置'} onDismiss={dismiss} dismissDisabled={busy}>
        <form
          className="stack"
          onSubmit={async (event) => {
            event.preventDefault();
            setBusy(true);
            setError(null);
            try {
              const saved = await saveLarkConfig(current?.id, { name, appId, brand, appSecret });
              setAppSecret('');
              onSaved(saved);
              await client.invalidateQueries({ queryKey: ['worker-lark'] });
              onClose();
            } catch {
              setError(new Error('Lark 配置保存未确认，请刷新配置列表后重试。'));
            } finally {
              setBusy(false);
            }
          }}
        >
          {!current ? (
            <p className="muted small" style={{ margin: 0 }}>
              前往飞书/Lark 开放平台 → 选择或新建企业自建应用 → 在「凭证与基础信息」中复制 App ID 与 App Secret。
            </p>
          ) : null}
          <div className="kv-grid">
            <FormField label="名称" htmlFor="lark-config-name">
              <input
                id="lark-config-name"
                className="input"
                value={name}
                maxLength={256}
                onChange={(event) => setName(event.target.value)}
                required
                autoFocus
                disabled={busy}
              />
            </FormField>
            <FormField label="平台">
              <SelectMenu
                value={brand}
                onChange={(value) => {
                  if (value === 'feishu' || value === 'lark') setBrand(value);
                }}
                ariaLabel="应用平台"
                options={[
                  { value: 'feishu', label: '飞书' },
                  { value: 'lark', label: 'Lark（国际版）' },
                ]}
                disabled={busy || Boolean(current)}
              />
            </FormField>
          </div>
          <FormField label="App ID" htmlFor="lark-app-id">
            <input
              id="lark-app-id"
              className="input mono"
              value={appId}
              onChange={(event) => setAppId(event.target.value)}
              required
              disabled={busy || Boolean(current)}
            />
          </FormField>
          <FormField
            label={current ? '更新共享 App Secret（影响引用环境）' : 'App Secret'}
            htmlFor="lark-app-secret"
            hint={current ? '留空保留原 Secret。' : undefined}
          >
            <PasswordInput
              id="lark-app-secret"
              value={appSecret}
              onChange={(event) => setAppSecret(event.target.value)}
              required={!current}
              maxLength={4096}
              autoComplete="new-password"
              disabled={busy}
            />
          </FormField>
          <ErrorBanner error={error} />
          <div className="dialog-actions">
            <button type="button" className="btn" disabled={busy} onClick={dismiss}>
              取消
            </button>
            <button className="btn btn-primary" disabled={busy} type="submit">
              保存
            </button>
          </div>
        </form>
      </Dialog>
  );
}

function InjectDialog({ config, onClose }: { config: Schemas['LarkConfig']; onClose: () => void }) {
  const client = useQueryClient();
  const environments = useQuery(injectionTargets);
  const targets = (environments.data ?? []).filter((item) => item.status === 'running');
  const [worker, setWorker] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [result, setResult] = useState<Schemas['LarkDelivery'] | null>(null);
  const native = useQuery({
    queryKey: ['worker-lark', worker],
    queryFn: () => getWorkerLark(worker),
    enabled: Boolean(worker),
    retry: false,
  });
  const accepted = native.data?.selection;
  const same = accepted?.id === config.id;
  const canApply =
    targets.some((item) => item.id === worker) &&
    native.isSuccess &&
    !native.isFetching &&
    native.data.supported &&
    !native.data.busy &&
    !busy;

  async function apply(configID: string) {
    setBusy(true);
    setError(null);
    setResult(null);
    try {
      setResult(await injectWorkerLark(worker, configID));
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
      void native.refetch();
      void client.invalidateQueries({ queryKey: ['lark-configs'] });
    }
  }

  return (
    <Dialog title={`注入 Lark · ${config.name}`} size="compact" onDismiss={onClose} dismissDisabled={busy}>
      <div className="stack">
        <FormField label="目标环境">
          <SelectMenu
            ariaLabel="选择目标环境"
            value={worker}
            onChange={(value) => {
              setWorker(value);
              setResult(null);
              setError(null);
            }}
            disabled={busy}
            placeholder="选择环境"
            searchable
            options={targets.map((item) => ({
              value: item.id,
              label: item.name,
              triggerLabel: item.name,
              searchText: `${item.name} ${item.id}`,
            }))}
          />
        </FormField>
        {environments.isPending ? (
          <Loading />
        ) : environments.isSuccess && !targets.length ? (
          <p className="muted small">暂无运行中的环境</p>
        ) : null}
        <ErrorBanner error={error ?? native.error ?? environments.error} />
        {worker ? (
          <div className="card-subtle stack-sm">
            <div className="row-between">
              <span className="small muted">
                {native.isFetching && !native.isPending ? '正在回读环境状态…' : '当前环境状态'}
              </span>
              <button
                type="button"
                className="btn btn-ghost btn-small"
                disabled={busy || native.isFetching}
                onClick={() => void native.refetch()}
              >
                <Icon name="refresh" size={13} className={native.isFetching ? 'spin' : undefined} />
                刷新环境状态
              </button>
            </div>
            <div className="kv-grid">
              <Field label="已接受的选择">
                {native.isError
                  ? '未确认'
                  : native.isPending
                    ? '读取中…'
                    : accepted
                      ? `${accepted.name} · ${accepted.appId}`
                      : '未注入'}
              </Field>
              <Field label="配置同步">{deliveryBadge(native.data?.delivery ?? 'unknown')}</Field>
              <Field label="Agent 生效">{deliveryBadge(native.data?.adoption ?? 'unknown')}</Field>
            </div>
            {native.data?.supported === false ? (
              <FeedbackBanner tone="danger">当前环境不支持热注入，请先显式更新运行组合。</FeedbackBanner>
            ) : null}
            {native.data?.busy ? (
              <FeedbackBanner tone="warning">用户登录尚未结束，请先完成或取消授权。</FeedbackBanner>
            ) : null}
          </div>
        ) : null}
        {busy ? <FeedbackBanner tone="info">正在提交 Lark 配置…</FeedbackBanner> : null}
        {result ? (
          <FeedbackBanner tone="info">
            本次请求：配置同步{DELIVERY[result.delivery]}；Agent 生效{DELIVERY[result.adoption]}。
          </FeedbackBanner>
        ) : null}
        <div className="dialog-actions">
          {same ? (
            <button type="button" className="btn btn-danger" style={{ marginRight: 'auto' }} disabled={!canApply} onClick={() => void apply('')}>
              移除
            </button>
          ) : null}
          <button type="button" className="btn" disabled={busy} onClick={onClose}>
            取消
          </button>
          <button
            type="button"
            className="btn btn-primary"
            disabled={!canApply || !config.secretSaved}
            onClick={() => void apply(config.id)}
          >
            注入
          </button>
        </div>
      </div>
    </Dialog>
  );
}
