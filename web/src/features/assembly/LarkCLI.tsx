import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import type { Schemas } from '../../api/client';
import { CopyButton, Dialog, EmptyState, ErrorBanner, Field, Icon, Loading, SelectMenu, useEditorDismiss } from '../../shared/ui';
import { getContainer, listAllContainers } from '../environments/api';
import { RuntimeCombinationCard } from '../environments/RuntimeCombinationCard';
import { checkWorkerLark, deleteLarkConfig, getWorkerLark, larkAuthorization, listLarkConfigs, logoutWorkerLark, saveLarkConfig, selectWorkerLark } from './lark-api';

const LABELS: Record<string, string> = {
  ready: '可用', unavailable: '未交付', unknown: '未确认', configured: '已配置', selected: '已选择', not_projected: '未投影', unconfirmed: '未确认', not_running: '未运行',
  current: '已更新', pending: '待更新', missing: '未登录', not_configured: '未配置', needs_refresh: '待原生刷新', verify_failed: '验证失败', error: '异常',
  starting: '正在发起', waiting: '等待授权', succeeded: '成功', partial: '权限不完整', completed: '已完成', failed: '失败', cancelled: '已取消', expired: '已过期',
};
export default function LarkCLI() {
  const configs = useQuery({ queryKey: ['lark-configs'], queryFn: listLarkConfigs });
  const workers = useQuery({ queryKey: ['containers', 'lark-targets'], queryFn: listAllContainers });
  const [editing, setEditing] = useState<Schemas['LarkConfig'] | 'new' | null>(null);
  const [deleting, setDeleting] = useState<Schemas['LarkConfig'] | null>(null);
  const [worker, setWorker] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  return <section className="stack" aria-label="Lark CLI">
    <div className="section-head"><h3>Lark CLI <span className="badge">{configs.data?.version ?? '1.0.99'}</span></h3><button className="btn btn-primary" onClick={() => setEditing('new')}><Icon name="plus" size={15} />新建应用配置</button></div>
    <ErrorBanner error={error ?? configs.error ?? workers.error} />
    {configs.isPending ? <Loading /> : configs.data?.items.length === 0 ? <EmptyState icon="terminal"><strong>暂无 Lark 应用配置</strong></EmptyState> : configs.data ? <div className="table-scroll"><table className="table github-config-table">
      <thead><tr><th>命名配置</th><th>应用</th><th>凭据存储</th><th>引用环境</th><th className="table-actions">操作</th></tr></thead>
      <tbody>{configs.data.items.map((config) => <tr key={config.id}>
        <td>{config.name}<div className="mono muted">{config.id}</div></td><td className="mono">{config.appId}<div className="muted">{config.brand === 'feishu' ? '飞书' : 'Lark'}</div></td>
        <td>{config.secretSaved ? 'Secret 已保存' : 'Secret 缺失'}</td>
        <td>{config.workers.length ? config.workers.map((id) => <div key={id}><Link to={`/environments/${encodeURIComponent(id)}`}>{id}</Link></div>) : '无'}</td>
        <td className="table-actions"><div className="row"><button className="btn btn-small" onClick={() => setEditing(config)}><Icon name="edit" size={14} />编辑</button><button className="btn btn-small btn-danger" disabled={config.workers.length > 0} onClick={() => { setError(null); setDeleting(config); }}><Icon name="trash" size={14} />删除</button></div></td>
      </tr>)}</tbody>
    </table></div> : null}
    <section className="card stack">
      <div className="section-head"><h3>环境接入</h3></div>
      <Field label="目标环境"><SelectMenu value={worker} onChange={setWorker} ariaLabel="Lark 目标环境" searchable placeholder="选择环境" options={(workers.data ?? []).map((item) => ({ value: item.id, label: item.name, searchText: `${item.name} ${item.id}` }))} /></Field>
      {worker ? <WorkerLark key={worker} id={worker} configs={configs.data?.items ?? []} onSelected={() => void configs.refetch()} /> : null}
    </section>
    {editing ? <ConfigDialog config={editing} onClose={() => { setEditing(null); void configs.refetch(); }} /> : null}
    {deleting ? <Dialog title="删除 Lark 应用配置" onDismiss={() => setDeleting(null)} dismissDisabled={busy}><div className="stack"><Field label="配置">{deleting.name}</Field><ErrorBanner error={error} /><div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setDeleting(null)}>取消</button><button className="btn btn-danger" disabled={busy} onClick={async () => {
      setBusy(true); setError(null);
      try { await deleteLarkConfig(deleting.id); setDeleting(null); await configs.refetch(); }
      catch (err) { setError(err); } finally { setBusy(false); }
    }}>确认删除</button></div></div></Dialog> : null}
  </section>;
}
function ConfigDialog({ config, onClose }: { config: Schemas['LarkConfig'] | 'new'; onClose: () => void }) {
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
    try { await saveLarkConfig(current?.id, { name, appId, brand, appSecret }); setAppSecret(''); await client.invalidateQueries({ queryKey: ['worker-lark'] }); onClose(); }
    catch (err) { setError(err); } finally { setBusy(false); }
  }}>
    <label className="form-field"><span>名称</span><input value={name} maxLength={256} onChange={(event) => setName(event.target.value)} required autoFocus disabled={busy} /></label>
    <label className="form-field"><span>App ID</span><input value={appId} onChange={(event) => setAppId(event.target.value)} required disabled={busy || Boolean(current)} /></label>
    <Field label="平台"><SelectMenu value={brand} onChange={(value) => { if (value === 'feishu' || value === 'lark') setBrand(value); }} ariaLabel="应用平台" options={[{ value: 'feishu', label: '飞书' }, { value: 'lark', label: 'Lark' }]} disabled={busy || Boolean(current)} /></Field>
    <label className="form-field"><span>{current ? '更新 App Secret' : 'App Secret'}</span><input type="password" value={appSecret} onChange={(event) => setAppSecret(event.target.value)} required={!current} maxLength={4096} autoComplete="new-password" disabled={busy} /></label>
    <ErrorBanner error={error} /><div className="dialog-actions"><button type="button" className="btn" disabled={busy} onClick={dismiss}>取消</button><button className="btn btn-primary" disabled={busy} type="submit">保存</button></div>
  </form></Dialog>{protection}</>;
}
function WorkerLark({ id, configs, onSelected }: { id: string; configs: Schemas['LarkConfig'][]; onSelected: () => void }) {
  const client = useQueryClient();
  const detail = useQuery({ queryKey: ['environment', id], queryFn: () => getContainer(id) });
  const native = useQuery({ queryKey: ['worker-lark', id], queryFn: () => getWorkerLark(id) });
  const [target, setTarget] = useState<string | null>(null);
  const [confirming, setConfirming] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [login, setLogin] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [receipt, setReceipt] = useState('');
  const selected = configs.find((config) => config.workers.includes(id));
  const value = target ?? selected?.id ?? '';
  const state = native.data;
  const running = detail.data?.status === 'running';
  async function check(identity: 'bot' | 'user') {
    setBusy(true); setError(null);
    try { client.setQueryData(['worker-lark', id], await checkWorkerLark(id, identity)); }
    catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <div className="stack">
    <ErrorBanner error={error ?? detail.error ?? native.error} />
    <Field label="应用配置"><SelectMenu value={value} onChange={setTarget} ariaLabel="Lark 应用配置" disabled={busy} options={[{ value: '', label: '未接入' }, ...configs.map((config) => ({ value: config.id, label: config.name, note: config.appId, disabled: !config.secretSaved }))]} /></Field>
    <div className="row"><button className="btn" disabled={busy || !detail.data || value === (selected?.id ?? '')} onClick={() => { setConfirmed(false); setConfirming(true); }}>{value ? '接入应用' : '断开应用'}</button><button className="btn btn-small" disabled={busy || native.isFetching} onClick={() => { setReceipt(''); void native.refetch(); void detail.refetch(); }}>刷新状态</button>{receipt ? <span className="badge">{receipt}</span> : null}</div>
    {state ? <>
      <div className="field-grid">
        <Field label="程序">{LABELS[state.program]}{state.version ? ` · ${state.version}` : ''}</Field>
        <Field label="原生应用"><span className="mono">{state.appId || '—'}</span> · {LABELS[state.application]}</Field>
        <Field label="Secret 投影">{LABELS[state.secretProjection]}</Field><Field label="密钥实际采用">{LABELS[state.adoption]}</Field><Field label="默认身份">{state.defaultAs === 'bot' ? 'bot' : '未确认'}</Field>
      </div>
      <div className="table-scroll"><table className="table"><thead><tr><th>身份</th><th>状态</th><th>验证</th><th>到期时间</th><th className="table-actions">操作</th></tr></thead><tbody>
        {(['bot', 'user'] as const).map((identity) => <tr key={identity}><td>{identity}{identity === 'user' && state.user.userName ? <div className="muted">{state.user.userName}</div> : null}</td><td>{LABELS[state[identity].status]}</td><td>{state[identity].verified === undefined ? '未验证' : state[identity].verified ? '成功' : '失败'}</td><td>{state[identity].expiresAt || '—'}</td><td className="table-actions"><div className="row"><button className="btn btn-small" disabled={busy || !running || state.defaultAs !== 'bot'} onClick={() => void check(identity)}>只读验证</button>{identity === 'user' ? <><button className="btn btn-small" disabled={busy || !running || state.busy || state.defaultAs !== 'bot'} onClick={() => setLogin(true)}>用户授权</button><button className="btn btn-small" disabled={busy || !running || state.busy || state.user.status === 'missing'} onClick={async () => {
          setBusy(true); setError(null); try { const out = await logoutWorkerLark(id); client.setQueryData(['worker-lark', id], out); setReceipt(`本地退出${LABELS[out.logout ?? 'unknown']}`); } catch (err) { setError(err); } finally { setBusy(false); }
        }}>本地退出</button></> : null}</div></td></tr>)}
      </tbody></table></div>
      {state.user.scope ? <Field label="用户 Scopes"><span className="mono">{state.user.scope}</span></Field> : null}
      {state.user.refreshExpiresAt ? <Field label="刷新期限">{state.user.refreshExpiresAt}</Field> : null}
      {state.call ? <Field label={`${state.callIdentity ?? 'bot'} 只读调用`}>{LABELS[state.call]}{state.errorCode !== undefined ? ` · ${state.errorCode}` : ''}</Field> : null}
      {state.errorType ? <Field label="调用错误">{state.errorType}</Field> : null}
      {state.missingScopes?.length ? <Field label="缺失权限">{state.missingScopes.join(' ')}</Field> : null}
    </> : native.isPending ? <Loading /> : null}
    {detail.data && detail.data.resident?.combination?.larkVersion !== '1.0.99' ? <RuntimeCombinationCard detail={detail.data} /> : null}
    {confirming ? <Dialog title={value ? '接入 Lark 应用' : '断开 Lark 应用'} onDismiss={() => setConfirming(false)} dismissDisabled={busy}><div className="stack"><Field label="环境">{detail.data?.name}</Field><Field label="应用">{configs.find((config) => config.id === value)?.appId ?? '未接入'}</Field><label className="confirm-check"><input type="checkbox" checked={confirmed} onChange={(event) => setConfirmed(event.target.checked)} />确认维护并允许替换 Pod、中断会话</label><ErrorBanner error={error} /><div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => setConfirming(false)}>取消</button><button className="btn btn-danger" disabled={busy || !confirmed || !detail.data} onClick={async () => {
      if (!detail.data) return; setBusy(true); setError(null);
      try { await selectWorkerLark(id, value, detail.data.version, confirmed); setConfirming(false); setReceipt('选择已受理'); onSelected(); await detail.refetch(); await native.refetch(); }
      catch (err) { setError(err); await detail.refetch(); onSelected(); } finally { setBusy(false); }
    }}>确认{value ? '接入' : '断开'}</button></div></div></Dialog> : null}
    {login ? <LoginDialog worker={id} onClose={() => { setLogin(false); void native.refetch(); }} /> : null}
  </div>;
}
function LoginDialog({ worker, onClose }: { worker: string; onClose: () => void }) {
  const [id] = useState(() => crypto.randomUUID());
  const [scopes, setScopes] = useState('');
  const [started, setStarted] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const client = useQueryClient();
  const key = ['lark-authorization', worker, id];
  const attempt = useQuery({ queryKey: key, queryFn: () => larkAuthorization(worker, id, 'GET'), enabled: started && !busy, refetchInterval: (query) => !query.state.data || ['starting', 'waiting'].includes(query.state.data.state) ? 1500 : false, retry: false });
  const result = attempt.data;
  async function close() {
    if (!started) { onClose(); return; }
    setBusy(true); setError(null);
    try { const out = await larkAuthorization(worker, id, 'DELETE'); client.setQueryData(key, out); if (out.native) client.setQueryData(['worker-lark', worker], out.native); onClose(); }
    catch (err) { setError(err); } finally { setBusy(false); }
  }
  return <Dialog title="Lark 用户授权" onDismiss={() => void close()} dismissDisabled={busy}><div className="stack">
    <label className="form-field"><span>Scopes</span><textarea value={scopes} rows={3} onChange={(event) => setScopes(event.target.value)} disabled={started || busy} /></label>
    <ErrorBanner error={error ?? attempt.error} />
    {result ? <Field label="授权状态">{LABELS[result.state]}</Field> : null}
    {result?.userCode ? <div className="github-device-code"><span className="field-label">验证码</span><div className="github-device-code-value"><strong className="mono">{result.userCode}</strong><CopyButton value={result.userCode} label="复制验证码" /></div>{result.verificationUri ? <a className="github-verification-link" href={result.verificationUri} target="_blank" rel="noreferrer">打开授权页面</a> : null}</div> : result?.verificationUri ? <a href={result.verificationUri} target="_blank" rel="noreferrer">打开授权页面</a> : null}
    {result?.granted ? <Field label="已授权">{result.granted.join(' ') || '无'}</Field> : null}{result?.missing?.length ? <Field label="缺失权限">{result.missing.join(' ')}</Field> : null}
    {result?.refreshTokenIssued !== undefined ? <Field label="可刷新">{result.refreshTokenIssued ? '是' : '否'}</Field> : null}
    {result?.reason ? <Field label="操作结果">{result.reason}</Field> : null}
    {result?.native ? <Field label="原生用户状态">{LABELS[result.native.user.status]}</Field> : null}
    <div className="dialog-actions"><button className="btn" disabled={busy} onClick={() => void close()}>{started && (!result || ['starting', 'waiting'].includes(result.state)) ? '取消授权' : '关闭'}</button>{!started ? <button className="btn btn-primary" disabled={busy || !scopes.trim()} onClick={async () => {
      setStarted(true); setBusy(true); setError(null);
      try { const out = await larkAuthorization(worker, id, 'PUT', scopes.trim().split(/[\s,]+/)); client.setQueryData(key, out); }
      catch (err) { setError(err); } finally { setBusy(false); }
    }}>开始授权</button> : null}</div>
  </div></Dialog>;
}
