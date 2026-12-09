import { useState, type ReactNode } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import type { Schemas } from '../../api/client';
import { Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu, useEditorDismiss } from '../../shared/ui';
import { deleteLarkConfig, getWorkerLark, injectWorkerLark, listLarkConfigs, saveLarkConfig } from './lark-api';
import { injectionTargets } from './injection-targets';
import { LarkAuthorizationDialog } from './LarkAuthorizationDialog';

const DELIVERY = { succeeded: '已确认', failed: '失败', unknown: '未确认' };

export default function LarkCLI({ renderHeader }: { renderHeader: (action: ReactNode) => ReactNode }) {
  const configs = useQuery({ queryKey: ['lark-configs'], queryFn: listLarkConfigs });
  const [editing, setEditing] = useState<Schemas['LarkConfig'] | 'new' | null>(null);
  const [deleting, setDeleting] = useState<Schemas['LarkConfig'] | null>(null);
  const [injecting, setInjecting] = useState<Schemas['LarkConfig'] | null>(null);
  const [authorizing, setAuthorizing] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [deliveries, setDeliveries] = useState<Schemas['LarkDelivery'][] | null>(null);
  const empty = configs.isSuccess && configs.data.items.length === 0;
  const authorization = configs.data?.items.find((config) => config.id === authorizing);
  return <>
    {renderHeader(!empty ? <button className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}><Icon name="plus" size={15} />新建 Lark 配置</button> : null)}
    <section className="stack" aria-label="Lark CLI">
      <ErrorBanner error={error ?? configs.error} />
      {deliveries?.length ? <section className="stack" aria-label="Lark 轮换结果"><strong>源配置已保存</strong><div className="table-scroll"><table className="table"><thead><tr><th>环境</th><th>投影交付</th><th>原生采用</th></tr></thead><tbody>{deliveries.map((item) => <tr key={item.workerId}><td><Link to={`/environments/${encodeURIComponent(item.workerId)}`}>{item.workerId}</Link></td><td>{DELIVERY[item.delivery]}</td><td>{DELIVERY[item.adoption]}</td></tr>)}</tbody></table></div></section> : null}
      {configs.isPending ? <Loading /> : empty ? (
        <EmptyState icon="code">
          <strong>暂无 Lark 配置</strong>
          <button type="button" className="btn btn-primary" disabled={busy} onClick={() => setEditing('new')}>
            <Icon name="plus" size={15} />新建 Lark 配置
          </button>
        </EmptyState>
      ) : configs.data?.items.length ? (
        <div className="table-scroll"><table className="table github-config-table">
          <thead><tr><th>命名配置</th><th>应用</th><th>凭据存储</th><th>引用环境</th><th className="table-actions">操作</th></tr></thead>
          <tbody>{configs.data.items.map((config) => <tr key={config.id}>
            <td>{config.name}<div className="mono muted">{config.id}</div></td>
            <td>{config.appId}<div className="muted">{config.brand === 'feishu' ? '飞书' : 'Lark'}</div></td>
            <td>{config.secretSaved ? 'Secret 已保存' : 'Secret 缺失'}</td>
            <td>{config.workers.length ? <details><summary>{config.workers.length} 台环境</summary>{config.workers.map(id => <div key={id}><Link to={`/environments/${encodeURIComponent(id)}`}>{id}</Link></div>)}</details> : '无'}</td>
            <td className="table-actions"><div className="row">
              <button className="btn btn-small" disabled={busy} onClick={() => setInjecting(config)}><Icon name="upload" size={14} />注入</button>
              <button className="btn btn-small" disabled={busy || !config.workers.length} onClick={() => setAuthorizing(config.id)}><Icon name="external" size={14} />用户授权</button>
              <button className="btn btn-small" disabled={busy} onClick={() => setEditing(config)}><Icon name="edit" size={14} />编辑</button>
              <button className="btn btn-small btn-danger" disabled={busy || config.workers.length > 0} onClick={() => { setError(null); setDeleting(config); }}><Icon name="trash" size={14} />删除</button>
            </div></td>
          </tr>)}</tbody>
        </table></div>
      ) : null}
    </section>
    {editing ? <ConfigDialog config={editing} onSaved={(saved) => setDeliveries(saved.deliveries ?? null)} onClose={() => { setEditing(null); void configs.refetch(); }} /> : null}
    {injecting ? <InjectDialog config={injecting} onClose={() => setInjecting(null)} /> : null}
    {authorization ? <LarkAuthorizationDialog config={authorization} onClose={() => setAuthorizing(null)} /> : null}
    {deleting ? <Dialog title="删除 Lark 应用配置" onDismiss={() => setDeleting(null)} dismissDisabled={busy}><div className="stack"><Field label="配置">{deleting.name}</Field><ErrorBanner error={error} /><div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={async () => {
      setBusy(true); setError(null);
      try { await deleteLarkConfig(deleting.id); setDeleting(null); await configs.refetch(); }
      catch (err) { setError(err); } finally { setBusy(false); }
    }}>确认删除</button></div></div></Dialog> : null}
  </>;
}
function ConfigDialog({ config, onClose, onSaved }: { config: Schemas['LarkConfig'] | 'new'; onClose: () => void; onSaved: (saved: Schemas['LarkConfig']) => void }) {
  const client = useQueryClient();
  const current = config === 'new' ? undefined : config;
  const [name, setName] = useState(current?.name ?? '');
  const [appId, setAppId] = useState(current?.appId ?? '');
  const [brand, setBrand] = useState<'feishu' | 'lark'>(current?.brand ?? 'feishu');
  const [appSecret, setAppSecret] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const { dismiss, protection } = useEditorDismiss(name !== (current?.name ?? '') || appId !== (current?.appId ?? '') || brand !== (current?.brand ?? 'feishu') || appSecret !== '', busy, onClose);
  return <><Dialog title={current ? '编辑 Lark 应用配置' : '新建 Lark 应用配置'} onDismiss={dismiss} dismissDisabled={busy}><form className="stack" onSubmit={async (event) => {
    event.preventDefault(); setBusy(true); setError(null);
    try { const saved = await saveLarkConfig(current?.id, { name, appId, brand, appSecret }); setAppSecret(''); onSaved(saved); await client.invalidateQueries({ queryKey: ['worker-lark'] }); onClose(); }
    catch { setError(new Error('Lark 配置保存未确认，请刷新配置列表后重试。')); } finally { setBusy(false); }
  }}>
    <div className="form-row">
      <label className="form-field"><span>名称</span><input value={name} maxLength={256} onChange={(event) => setName(event.target.value)} required autoFocus disabled={busy} /></label>
      <div className="form-field"><span>平台</span><SelectMenu value={brand} onChange={(value) => { if (value === 'feishu' || value === 'lark') setBrand(value); }} ariaLabel="应用平台" options={[{ value: 'feishu', label: '飞书' }, { value: 'lark', label: 'Lark（国际版）' }]} disabled={busy || Boolean(current)} /></div>
    </div>
    <label className="form-field"><span>App ID</span><input value={appId} onChange={(event) => setAppId(event.target.value)} required disabled={busy || Boolean(current)} /></label>
    <label className="form-field"><span>{current ? '更新共享 App Secret（影响引用环境）' : 'App Secret'}</span><input type="password" value={appSecret} onChange={(event) => setAppSecret(event.target.value)} required={!current} maxLength={4096} autoComplete="new-password" disabled={busy} /></label>
    {current && <small className="muted">留空保留原 Secret。</small>}
    <ErrorBanner error={error} /><div className="dialog-actions"><button type="button" className="btn" disabled={busy} onClick={dismiss}>取消</button><button className="btn btn-primary" disabled={busy} type="submit">保存</button></div>
  </form></Dialog>{protection}</>;
}

function InjectDialog({ config, onClose }: { config: Schemas['LarkConfig']; onClose: () => void }) {
  const client = useQueryClient();
  const environments = useQuery(injectionTargets);
  const targets = (environments.data ?? []).filter((item) => item.status === 'running');
  const [worker, setWorker] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [result, setResult] = useState<Schemas['LarkDelivery'] | null>(null);
  const native = useQuery({ queryKey: ['worker-lark', worker], queryFn: () => getWorkerLark(worker), enabled: Boolean(worker), retry: false });
  const accepted = native.data?.selection;
  const same = accepted?.id === config.id;
  const canApply = targets.some((item) => item.id === worker) && native.isSuccess && !native.isFetching && native.data.supported && !native.data.busy && !busy;
  async function apply(configID: string) {
    setBusy(true); setError(null); setResult(null);
    try { setResult(await injectWorkerLark(worker, configID)); }
    catch (err) { setError(err); }
    finally {
      setBusy(false);
      void native.refetch();
      void client.invalidateQueries({ queryKey: ['lark-configs'] });
    }
  }
  return <Dialog title={`注入 Lark · ${config.name}`} onDismiss={onClose} dismissDisabled={busy}><div className="stack">
    <label className="form-field"><span>目标环境</span><SelectMenu ariaLabel="选择目标环境" value={worker} onChange={(value) => { setWorker(value); setResult(null); setError(null); }} disabled={busy} placeholder="选择环境" searchable options={targets.map((item) => ({ value: item.id, label: item.name, triggerLabel: item.name, searchText: `${item.name} ${item.id}` }))} /></label>
    {environments.isPending ? <Loading /> : environments.isSuccess && !targets.length ? <p className="muted">暂无运行中的环境</p> : null}
    <ErrorBanner error={error ?? native.error ?? environments.error} />
    {worker ? <>
      {native.isFetching && !native.isPending ? <p role="status">正在回读环境状态…</p> : null}
      <Field label="已接受的选择">{native.isError ? '未确认' : native.isPending ? '读取中…' : accepted ? `${accepted.name} · ${accepted.appId}` : '未注入'}</Field>
      <Field label="投影交付">{DELIVERY[native.data?.delivery ?? 'unknown']}</Field>
      <Field label="原生采用">{DELIVERY[native.data?.adoption ?? 'unknown']}</Field>
      {native.data?.supported === false ? <p role="alert">当前环境不支持热注入，请先显式更新运行组合。</p> : null}
      <button type="button" className="btn btn-ghost btn-small" disabled={busy || native.isFetching} onClick={() => void native.refetch()}>刷新环境状态</button>
      {native.data?.busy ? <p role="status">用户登录尚未结束，请先完成或取消授权。</p> : null}
    </> : null}
    {busy ? <p role="status">正在提交 Lark 配置…</p> : null}
    {result ? <p role="status">本次请求：投影交付{DELIVERY[result.delivery]}；原生采用{DELIVERY[result.adoption]}。</p> : null}
    <div className="dialog-actions">
      {same ? <button className="btn" disabled={!canApply} onClick={() => void apply('')}>移除</button> : null}
      <button className="btn" disabled={busy} onClick={onClose}>取消</button>
      <button className="btn btn-primary" disabled={!canApply || !config.secretSaved} onClick={() => void apply(config.id)}>注入</button>
    </div>
  </div></Dialog>;
}
